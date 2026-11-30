package api

import (
	"bytes"
	"compress/gzip"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 一份足够大、可压缩的文本资源：重复内容让 gzip 的比值明显，断言不会因为
// "压完反而更大"而误判。
func compressibleJS() []byte {
	return []byte(strings.Repeat("console.log('congorag static asset');\n", 200))
}

func staticTestFS() fs.FS {
	big := compressibleJS()
	woff := bytes.Repeat([]byte{0x00, 0x01, 0x00, 0x00}, 512) // 2 KiB 的伪字体
	return fstest.MapFS{
		"index.html":                 {Data: []byte("<!doctype html><title>CongoRAG</title>")},
		"assets/app-ABCD1234.js":     {Data: big},
		"assets/app-ABCD1234.mjs":    {Data: big},
		"assets/font-ABCD1234.woff2": {Data: woff},
		"assets/tiny-ABCD1234.js":    {Data: []byte("1")},
		"favicon.svg":                {Data: []byte("<svg/>")},
	}
}

// newStaticEngine 只挂静态处理器，不经过 SPA 的缓存策略与兜底分支，
// 这样每条断言都只针对内容协商本身。
func newStaticEngine(fsys fs.FS) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	h := newStaticHandler(fsys)
	r.NoRoute(func(c *gin.Context) {
		h.serve(c, strings.TrimPrefix(c.Request.URL.Path, "/"))
	})
	return r
}

func request(r *gin.Engine, method, path string, header map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func gunzip(t *testing.T, body []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(body))
	require.NoError(t, err)
	out, err := io.ReadAll(zr)
	require.NoError(t, err)
	require.NoError(t, zr.Close())
	return out
}

func TestStatic_GzipWhenClientAcceptsIt(t *testing.T) {
	r := newStaticEngine(staticTestFS())

	w := request(r, http.MethodGet, "/assets/app-ABCD1234.js", map[string]string{"Accept-Encoding": "gzip, deflate"})

	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "gzip", w.Header().Get("Content-Encoding"),
		"客户端发了 gzip，内嵌产物就不该裸传")
	assert.Contains(t, w.Header().Get("Vary"), "Accept-Encoding")
	assert.Equal(t, compressibleJS(), gunzip(t, w.Body.Bytes()))
	assert.Less(t, w.Body.Len(), len(compressibleJS()), "压缩体必须真的更小")
}

func TestStatic_IdentityWithoutAcceptEncoding(t *testing.T) {
	r := newStaticEngine(staticTestFS())

	w := request(r, http.MethodGet, "/assets/app-ABCD1234.js", nil)

	require.Equal(t, http.StatusOK, w.Code)
	assert.Empty(t, w.Header().Get("Content-Encoding"))
	assert.Equal(t, compressibleJS(), w.Body.Bytes())
}

func TestStatic_NotModifiedCarriesETag(t *testing.T) {
	r := newStaticEngine(staticTestFS())

	first := request(r, http.MethodGet, "/assets/app-ABCD1234.js", nil)
	etag := first.Header().Get("ETag")
	require.NotEmpty(t, etag, "embed 的 ModTime 是零值，没有 ETag 就永远拿不到 304")

	second := request(r, http.MethodGet, "/assets/app-ABCD1234.js",
		map[string]string{"If-None-Match": etag})

	assert.Equal(t, http.StatusNotModified, second.Code)
	assert.Empty(t, second.Body.Bytes())
}

func TestStatic_RangeStaysIdentity(t *testing.T) {
	r := newStaticEngine(staticTestFS())

	w := request(r, http.MethodGet, "/assets/app-ABCD1234.js", map[string]string{
		"Accept-Encoding": "gzip",
		"Range":           "bytes=0-9",
	})

	require.Equal(t, http.StatusPartialContent, w.Code)
	assert.Empty(t, w.Header().Get("Content-Encoding"),
		"压缩后的字节偏移和原文件对不上，Range 必须走 identity")
	assert.Equal(t, compressibleJS()[:10], w.Body.Bytes())
}

func TestStatic_SmallAndPrecompressedFilesAreNotGzipped(t *testing.T) {
	r := newStaticEngine(staticTestFS())

	for _, path := range []string{"/assets/tiny-ABCD1234.js", "/assets/font-ABCD1234.woff2"} {
		w := request(r, http.MethodGet, path, map[string]string{"Accept-Encoding": "gzip"})
		require.Equal(t, http.StatusOK, w.Code, path)
		assert.Empty(t, w.Header().Get("Content-Encoding"), path)
	}
}

func TestStatic_HeadHasNoBodyButKeepsLength(t *testing.T) {
	r := newStaticEngine(staticTestFS())

	w := request(r, http.MethodHead, "/assets/app-ABCD1234.js", map[string]string{"Accept-Encoding": "gzip"})

	require.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "gzip", w.Header().Get("Content-Encoding"))
	assert.NotEmpty(t, w.Header().Get("Content-Length"))
	assert.Empty(t, w.Body.Bytes())
}

func TestStatic_ModuleScriptKeepsJavascriptMime(t *testing.T) {
	// .mjs 的类型由 MountSPA 注册；这里走完整的 SPA 路由，确保注册真的生效，
	// 否则浏览器会因为严格 MIME 校验拒绝加载 pdf.worker 的 module 版本。
	r := newSPARouter(t, fstest.MapFS{
		"web/index.html":               {Data: []byte("CongoRAG")},
		"web/assets/worker-ABC123.mjs": {Data: compressibleJS()},
	})

	w := request(r, http.MethodGet, "/assets/worker-ABC123.mjs", map[string]string{"Accept-Encoding": "gzip"})

	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Header().Get("Content-Type"), "javascript")
	assert.Equal(t, "gzip", w.Header().Get("Content-Encoding"))
}
