// Agent 端点：配置 CRUD、工具目录，运行启动/取消/恢复，还有步骤与事件流。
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

func (s *Server) ListToolCatalog(c *gin.Context) {
	entries, err := s.deps.Agent.ListToolCatalog(c.Request.Context())
	if err != nil {
		s.fail(c, err)
		return
	}
	c.JSON(http.StatusOK, toAPIToolCatalog(entries))
}

func (s *Server) ListAgents(c *gin.Context) {
	agents, err := s.deps.Agent.ListAgents(c.Request.Context())
	if err != nil {
		s.fail(c, err)
		return
	}
	c.JSON(http.StatusOK, toAPIAgentList(agents))
}

func (s *Server) CreateAgent(c *gin.Context) {
	var req CreateAgentRequest
	if !s.bindJSON(c, &req) {
		return
	}

	description, instruction := "", ""
	if req.Description != nil {
		description = *req.Description
	}
	if req.Instruction != nil {
		instruction = *req.Instruction
	}
	var toolNames []string
	if req.ToolNames != nil {
		toolNames = *req.ToolNames
	}

	a, err := s.deps.Agent.CreateAgent(c.Request.Context(), req.Name, description, instruction, toolNames)
	if err != nil {
		s.fail(c, err)
		return
	}
	c.JSON(http.StatusCreated, toAPIAgent(a))
}

func (s *Server) GetAgent(c *gin.Context, id openapi_types.UUID) {
	a, err := s.deps.Agent.GetAgent(c.Request.Context(), id)
	if err != nil {
		s.fail(c, err)
		return
	}
	c.JSON(http.StatusOK, toAPIAgent(a))
}

// UpdateAgent 改一个 Agent 的配置（issue #81）。
func (s *Server) UpdateAgent(c *gin.Context, id openapi_types.UUID) {
	var req UpdateAgentRequest
	if !s.bindJSON(c, &req) {
		return
	}

	a, err := s.deps.Agent.UpdateAgent(c.Request.Context(), id,
		req.Name, req.Description, req.Instruction, req.ToolNames)
	if err != nil {
		s.fail(c, err)
		return
	}
	c.JSON(http.StatusOK, toAPIAgent(a))
}

func (s *Server) ListAgentRuns(c *gin.Context, id openapi_types.UUID, params ListAgentRunsParams) {
	limit, cursor, ok := s.parseListParams(c, params.Limit, params.Cursor)
	if !ok {
		return
	}

	runs, next, err := s.deps.Agent.ListRuns(c.Request.Context(), id, cursor, limit)
	if err != nil {
		s.fail(c, err)
		return
	}
	c.JSON(http.StatusOK, AgentRunPage{
		Items:      toAPIAgentRunList(runs),
		NextCursor: nullableCursor(next),
	})
}

// StartAgentRun 和 SendMessage 同一个模式：请求体解析失败还能用
func (s *Server) StartAgentRun(c *gin.Context, id openapi_types.UUID, params StartAgentRunParams) {
	var req StartAgentRunRequest
	if !s.bindJSON(c, &req) {
		return
	}

	idempotencyKey := ""
	if params.IdempotencyKey != nil {
		idempotencyKey = strings.TrimSpace(*params.IdempotencyKey)
	}
	// 和 SendMessage 同一条判据：校验必须在 newSSESink 之前，超长键是
	if utf8.RuneCountInString(idempotencyKey) > conversation.MaxIdempotencyKeyLen {
		s.fail(c, fmt.Errorf("Idempotency-Key must not exceed %d characters: %w",
			conversation.MaxIdempotencyKeyLen, platform.ErrInvalid))
		return
	}

	sink := newSSESink(c)
	defer sink.Close()
	if _, err := s.deps.Agent.Start(c.Request.Context(), id, req.Input, idempotencyKey, sink); err != nil {
		s.deps.Logger.Warn("agent run failed",
			"request_id", platform.RequestIDFrom(c.Request.Context()),
			"agent_id", id, "error", err)
		// 这里和 SendMessage 一样要有兜底帧：失败事件是先持久化再发的，
		s.writeFallbackError(sink, err)
	}
}

func (s *Server) ListRunSteps(c *gin.Context, runId openapi_types.UUID) {
	steps, err := s.deps.Agent.ListSteps(c.Request.Context(), runId)
	if err != nil {
		s.fail(c, err)
		return
	}
	c.JSON(http.StatusOK, toAPIAgentRunStepList(steps))
}

// SubscribeRunEvents 和会话维度那条 SubscribeConversationEvents 逐条同形：
// 补发完已有的历史就结束响应，不持有连接等新事件。
func (s *Server) SubscribeRunEvents(c *gin.Context, runId openapi_types.UUID, params SubscribeRunEventsParams) {
	var after int64
	if params.AfterEventId != nil {
		after = *params.AfterEventId
	}

	// 先查一次 run，是为了让"这条 run 不存在"在切进 SSE 模式之前就以
	events, err := s.deps.Agent.RunEvents(c.Request.Context(), runId, after)
	if err != nil {
		s.fail(c, err)
		return
	}

	sink := newSSESink(c)
	defer sink.Close()
	for _, ev := range events {
		if err := sink.Emit(conversation.Event{ID: ev.ID, Type: ev.Type, Payload: ev.Payload}); err != nil {
			// 客户端在补发过程中断开了，没有更多可做的，停止继续写。
			return
		}
	}
	_ = sink.Flush()
}

// CancelAgentRun 取消一次在途运行（issue #55）。
func (s *Server) CancelAgentRun(c *gin.Context, runId openapi_types.UUID) {
	run, err := s.deps.Agent.Cancel(c.Request.Context(), runId)
	if err != nil {
		s.fail(c, err)
		return
	}
	c.JSON(http.StatusOK, toAPIAgentRun(run))
}

// ResumeAgentRun 从断点恢复一次被中断的运行（issue #64）。
// 锁死在 200 上，那时只能推一帧笼统的 error，这正是 issue #34 修过的那类
func (s *Server) ResumeAgentRun(c *gin.Context, runId openapi_types.UUID) {
	plan, err := s.deps.Agent.PrepareResume(c.Request.Context(), runId)
	if err != nil {
		s.fail(c, err)
		return
	}

	sink := newSSESink(c)
	defer sink.Close()
	if _, err := s.deps.Agent.Resume(c.Request.Context(), plan, sink); err != nil {
		s.deps.Logger.Warn("agent run resume failed",
			"request_id", platform.RequestIDFrom(c.Request.Context()),
			"run_id", runId, "error", err)
		s.writeFallbackError(sink, err)
	}
}
