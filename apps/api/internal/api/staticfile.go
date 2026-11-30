package api

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// 前端产物是 go:embed 进来的，ModTime 恒为零值：net/http 在零值时既不写
// Last-Modified 也不处理 If-Modified-Since，浏览器只能每次重下。这里用
// 内容哈希自己造校验器，把「回源取一遍 body」变成「回一个 304」。
//
// 压缩在这一层做，而不是在路由或反向代理上加：交付形态是单进程内嵌资源，
// 前面没有 nginx 之类会做内容协商的东西，http.FileServer 也不看
// Accept-Encoding，于是 2.57 MB 的产物一直是裸传的。
//
// 压缩结果按内容缓存：assets/ 下的文件名带内容哈希，同一个路径的字节在
// 进程生命周期内不会变，压一次就够；index.html 也只在发布换版时变。
// 缓存有上限，超了就退化成「每次现压」，不会因为有人塞大文件把内存吃穿。
const (
	staticMinCompressBytes = 1024
	staticGzipCacheLimit   = 8 << 20 // 8 MiB，约等于全部产物压缩后的 10 倍
)

type staticEntry struct {
	etag string
	gz   []byte
}

// staticHandler 负责一件事：把内嵌文件系统里的一个文件，按请求能接受的
// 形式发出去。路由、缓存策略、SPA 兜底都在 spa.go，这里只管字节。
type staticHandler struct {
	fs fs.FS

	mu    sync.Mutex
	files map[string]*staticEntry
	bytes int // 已缓存的压缩字节数，受 staticGzipCacheLimit 约束
}

func newStaticHandler(fsys fs.FS) *staticHandler {
	return &staticHandler{fs: fsys, files: make(map[string]*staticEntry)}
}

// serve 发送 name 指向的文件。name 由调用方给出，不接受请求路径直接拼接，
// 越界检查因此只需做一次 fs.Stat。
func (h *staticHandler) serve(c *gin.Context, name string) {
	info, err := fs.Stat(h.fs, name)
	if err != nil || info.IsDir() {
		writeProblem(c, http.StatusNotFound, Problem{
			Type: "not_found", Status: http.StatusNotFound, Title: strPtr("文件不存在"),
			Detail: strPtr(c.Request.Method + " " + c.Request.URL.Path),
		})
		return
	}

	entry, err := h.entry(name)
	if err != nil {
		writeProblem(c, http.StatusInternalServerError, Problem{
			Type: "internal", Status: http.StatusInternalServerError, Title: strPtr("读取静态资源失败"),
			Detail: strPtr(err.Error()),
		})
		return
	}

	c.Header("ETag", entry.etag)
	c.Header("Vary", "Accept-Encoding")

	if etagMatches(c.GetHeader("If-None-Match"), entry.etag) {
		c.Status(http.StatusNotModified)
		return
	}

	if h.canGzip(c, name, info.Size()) {
		if body, ok := h.gzipped(name, entry); ok {
			c.Header("Content-Encoding", "gzip")
			c.Header("Content-Type", contentTypeFor(name))
			c.Header("Content-Length", strconv.Itoa(len(body)))
			c.Status(http.StatusOK)
			if c.Request.Method != http.MethodHead {
				_, _ = c.Writer.Write(body)
			}
			return
		}
	}

	// 走到这里说明客户端没要压缩，或者这个文件不该压（已压缩格式、Range 请求）。
	// fs.File 不保证可 Seek，而 ServeContent 要用 ReadSeeker 支撑 Range 与 HEAD，
	// 所以读进内存再包一层：产物里最大的文件是 1.1 MB 的 pdf.worker，可接受。
	data, err := fs.ReadFile(h.fs, name)
	if err != nil {
		writeProblem(c, http.StatusInternalServerError, Problem{
			Type: "internal", Status: http.StatusInternalServerError, Title: strPtr("读取静态资源失败"),
			Detail: strPtr(err.Error()),
		})
		return
	}
	if ct := contentTypeFor(name); ct != "" {
		c.Header("Content-Type", ct)
	}
	c.Header("Accept-Ranges", "bytes")
	http.ServeContent(c.Writer, c.Request, name, time.Time{}, bytes.NewReader(data))
}

// entry 返回（必要时计算并缓存）文件的 ETag。
func (h *staticHandler) entry(name string) (*staticEntry, error) {
	h.mu.Lock()
	if e, ok := h.files[name]; ok {
		h.mu.Unlock()
		return e, nil
	}
	h.mu.Unlock()

	data, err := fs.ReadFile(h.fs, name)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	e := &staticEntry{etag: `"` + hex.EncodeToString(sum[:8]) + `"`}

	h.mu.Lock()
	defer h.mu.Unlock()
	if old, ok := h.files[name]; ok {
		return old, nil
	}
	h.files[name] = e
	return e, nil
}

// gzipped 返回压缩后的字节，首次调用时压缩并计入缓存预算。
//
// 超过预算就不再缓存新条目，但仍返回刚压好的这一份：退化的是重复请求的
// CPU，不是正确性。
func (h *staticHandler) gzipped(name string, e *staticEntry) ([]byte, bool) {
	h.mu.Lock()
	if e.gz != nil {
		body := e.gz
		h.mu.Unlock()
		return body, true
	}
	h.mu.Unlock()

	data, err := fs.ReadFile(h.fs, name)
	if err != nil {
		return nil, false
	}
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	if err != nil {
		return nil, false
	}
	if _, err := zw.Write(data); err != nil {
		_ = zw.Close()
		return nil, false
	}
	if err := zw.Close(); err != nil {
		return nil, false
	}
	// 压不小就别发：极小的文件加上 gzip 头尾反而更大。
	if buf.Len() >= len(data) {
		return nil, false
	}

	body := buf.Bytes()
	h.mu.Lock()
	if h.bytes+len(body) <= staticGzipCacheLimit {
		e.gz = body
		h.bytes += len(body)
	}
	h.mu.Unlock()
	return body, true
}

// canGzip 判断这次请求能不能用压缩体。
//
// Range 请求必须走 identity：压缩后的字节偏移和原文件对不上，
// ServeContent 的 206 语义会被破坏。这条规则不能依赖"哪个客户端恰好不发 Range"。
func (h *staticHandler) canGzip(c *gin.Context, name string, size int64) bool {
	if size < staticMinCompressBytes {
		return false
	}
	if c.Request.Method != http.MethodGet && c.Request.Method != http.MethodHead {
		return false
	}
	if c.GetHeader("Range") != "" {
		return false
	}
	if !acceptsGzip(c.GetHeader("Accept-Encoding")) {
		return false
	}
	return compressible(contentTypeFor(name))
}

func acceptsGzip(header string) bool {
	for _, part := range strings.Split(header, ",") {
		token := strings.TrimSpace(part)
		if i := strings.IndexByte(token, ';'); i >= 0 {
			token = strings.TrimSpace(token[:i])
		}
		if strings.EqualFold(token, "gzip") {
			return true
		}
	}
	return false
}

// compressible 只对文本类资源压缩。字体、图片、PDF 本身已经压过，
// 再压一遍既费 CPU 又几乎不减小体积。
func compressible(ct string) bool {
	if ct == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return false
	}
	if strings.HasPrefix(mediaType, "text/") {
		return true
	}
	switch mediaType {
	case "application/javascript", "application/json", "application/xml",
		"application/wasm", "application/manifest+json", "image/svg+xml":
		return true
	}
	return false
}

func contentTypeFor(name string) string {
	return mime.TypeByExtension(path.Ext(name))
}

// etagMatches 实现 If-None-Match 的比较，含 W/ 前缀与逗号列表，
// 以及 RFC 9110 里"*"匹配任意当前表示的那条。
func etagMatches(header, etag string) bool {
	if header == "" {
		return false
	}
	for _, candidate := range strings.Split(header, ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate == "*" {
			return true
		}
		candidate = strings.TrimPrefix(candidate, "W/")
		if candidate == etag {
			return true
		}
	}
	return false
}

func strPtr(s string) *string { return &s }
