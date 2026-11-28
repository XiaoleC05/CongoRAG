// 会话、消息与 SSE 端点：建/删/列会话、发消息（流式）、补发事件。
package api

import (
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/XiaoleC05/CongoRAG/internal/conversation"
	"github.com/XiaoleC05/CongoRAG/internal/platform"
)

// CreateConversation 是唯一一个"看起来空"的 body 也能通过的端点：
func (s *Server) CreateConversation(c *gin.Context) {
	var req CreateConversationRequest
	if !s.bindJSON(c, &req) {
		return
	}

	title := ""
	if req.Title != nil {
		title = *req.Title
	}

	conv, err := s.deps.Conversation.CreateConversation(c.Request.Context(), title, req.KnowledgeBaseId)
	if err != nil {
		s.fail(c, err)
		return
	}
	c.JSON(http.StatusCreated, toAPIConversation(conv))
}

func (s *Server) DeleteConversation(c *gin.Context, id openapi_types.UUID) {
	if err := s.deps.Conversation.DeleteConversation(c.Request.Context(), id); err != nil {
		s.fail(c, err)
		return
	}
	c.Status(http.StatusNoContent)
}

func (s *Server) ListConversations(c *gin.Context, params ListConversationsParams) {
	limit, cursor, ok := s.parseListParams(c, params.Limit, params.Cursor)
	if !ok {
		return
	}

	convs, next, err := s.deps.Conversation.ListConversations(c.Request.Context(), cursor, limit)
	if err != nil {
		s.fail(c, err)
		return
	}
	// 空切片不是 nil：契约里 items 是数组，nil 会序列化成 null，
	// 前端拿到 null 去 .map() 直接崩（和 toAPIKBList 那条同一个约定）。
	out := make([]Conversation, 0, len(convs))
	for _, cv := range convs {
		out = append(out, toAPIConversation(cv))
	}
	c.JSON(http.StatusOK, ConversationPage{Items: out, NextCursor: nullableCursor(next)})
}

func (s *Server) ListConversationMessages(c *gin.Context, id openapi_types.UUID, params ListConversationMessagesParams) {
	limit, cursor, ok := s.parseListParams(c, params.Limit, params.Cursor)
	if !ok {
		return
	}

	msgs, next, err := s.deps.Conversation.ListMessages(c.Request.Context(), id, cursor, limit)
	if err != nil {
		s.fail(c, err)
		return
	}
	c.JSON(http.StatusOK, MessagePage{
		Items:      toAPIMessageList(msgs),
		NextCursor: nullableCursor(next),
	})
}

// SendMessage 是全项目唯一一个"成功路径不调用 s.fail"的 handler，
func (s *Server) SendMessage(c *gin.Context, id openapi_types.UUID, params SendMessageParams) {
	var req SendMessageRequest
	if !s.bindJSON(c, &req) {
		return
	}

	idempotencyKey := ""
	if params.IdempotencyKey != nil {
		idempotencyKey = strings.TrimSpace(*params.IdempotencyKey)
	}
	// 校验必须放在 newSSESink 之前：sink 一构造出来，响应就切进 SSE 模式，
	if utf8.RuneCountInString(idempotencyKey) > conversation.MaxIdempotencyKeyLen {
		s.fail(c, fmt.Errorf("Idempotency-Key must not exceed %d characters: %w",
			conversation.MaxIdempotencyKeyLen, platform.ErrInvalid))
		return
	}

	sink := newSSESink(c)
	defer sink.Close()
	// Send 的返回值只用于日志和兜底，一旦切到 SSE 模式，错误已经通过
	if err := s.deps.Conversation.Send(c.Request.Context(), id, req.Text, idempotencyKey, sink); err != nil {
		s.deps.Logger.Warn("send message failed",
			"request_id", platform.RequestIDFrom(c.Request.Context()),
			"conversation_id", id, "error", err)
		s.writeFallbackError(sink, err)
	}
}

// writeFallbackError 是"失败必须对客户端可见"的最后一道保障。
func (s *Server) writeFallbackError(sink *sseSink, cause error) {
	if sink.errorFrameSent {
		return
	}

	status, typ, _ := classify(cause)
	detail := innermostMessage(cause)
	if status >= http.StatusInternalServerError {
		// 和 fail 对 5xx 的处理一致：不把内部错误原文（可能带 SQL 片段、
		// 表名、连接串）漏给客户端。
		detail = "服务内部错误"
	}

	// 这一帧不查库也不写库，是唯一能在数据库不可用时送达的通道，
	// 所以写失败除了让连接自己坏掉，没有别的补救。
	_ = sink.writeFallbackError(sseErrorData{Type: typ, Detail: detail})
}

func (s *Server) SubscribeConversationEvents(c *gin.Context, id openapi_types.UUID, params SubscribeConversationEventsParams) {
	var after int64
	if params.AfterEventId != nil {
		after = *params.AfterEventId
	}

	events, err := s.deps.Conversation.EventsAfter(c.Request.Context(), id, after)
	if err != nil {
		s.fail(c, err)
		return
	}

	sink := newSSESink(c)
	defer sink.Close()
	for _, ev := range events {
		if err := sink.Emit(conversation.Event{ID: ev.ID, Type: ev.Type, Payload: ev.Payload}); err != nil {
			// 客户端在补发历史事件的过程中断开了，没有更多可做的，
			// 停止继续写，让 handler 正常返回。
			return
		}
	}
	_ = sink.Flush()

	// 补发完历史事件就直接结束这次响应，不保持连接等待新事件。
}
