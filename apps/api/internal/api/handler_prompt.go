// Prompt 注册表端点（v6.3.0）：把提示词作为可审计资产暴露给界面。
package api

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/XiaoleC05/CongoRAG/internal/prompt"
)

// ListPrompts 返回全部提示词条目（按 key 字典序）。
func (s *Server) ListPrompts(c *gin.Context) {
	entries := prompt.Catalog()
	out := make([]PromptEntry, 0, len(entries))
	for _, e := range entries {
		out = append(out, toAPIPromptEntry(e))
	}
	c.JSON(http.StatusOK, out)
}
