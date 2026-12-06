package openai

import (
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func writeDecisionsInvalidRequest(c *gin.Context, message string) {
	c.JSON(http.StatusBadRequest, handlers.ErrorResponse{
		Error: handlers.ErrorDetail{
			Message: message,
			Type:    "invalid_request_error",
		},
	})
}

func validateDecisionsRequest(raw []byte) string {
	root := ojson.ParseBytes(raw)
	if !ojson.ValidBytes(raw) || !root.IsObject() {
		return "Invalid JSON body"
	}
	if stream := root.Get("stream"); stream.Exists() && stream.Type != ojson.False {
		return "Streaming is not supported for the Decisions API"
	}
	if model := root.Get("model"); model.Type != ojson.String || strings.TrimSpace(model.String()) == "" {
		return "Missing required parameter: 'model'"
	}
	input := root.Get("input")
	if !input.Exists() || input.Type == ojson.Null {
		return "Missing required parameter: 'input'"
	}
	if input.Type != ojson.String && !input.IsArray() && !input.IsObject() {
		return "input must be a string or structured input"
	}
	questions := root.Get("questions")
	if !questions.IsArray() || len(questions.Array()) == 0 {
		return "Missing required parameter: 'questions'"
	}
	message := ""
	questions.ForEach(func(_, question ojson.Result) bool {
		if !question.IsObject() {
			message = "each question must be a JSON object"
			return false
		}
		return true
	})
	return message
}

// decisionsExecutionRoute selects the Decisions transport for a model.
// Models with a credential that declares Decisions support use the native
// Decisions protocol. Otherwise, models served by a Codex or OpenAI-compatible
// account use the Responses-format passthrough that those executors forward to
// their /decisions endpoint. Remaining models, including models not registered
// locally (Home mode), use the native protocol.
func (h *OpenAIAPIHandler) decisionsExecutionRoute(model string) (entryProtocol, alt string) {
	native := translator.FormatOpenAIDecisions.String()
	if h.AuthManager != nil && len(h.AuthManager.DecisionsProvidersForModel(model)) != 0 {
		return native, ""
	}
	providers := handlers.RegisteredModelProviders(model, thinking.ParseSuffix(model).ModelName)
	for _, provider := range providers {
		if handlers.IsDecisionsPassthroughProvider(provider) {
			return constant.OpenaiResponse, handlers.DecisionsPassthroughAlt
		}
	}
	return native, ""
}

// Decisions handles POST /v1/decisions as a non-streaming structured decision
// request. Question types are validated by the upstream API.
func (h *OpenAIAPIHandler) Decisions(c *gin.Context) {
	raw, err := h.ReadRequestBody(c)
	if err != nil {
		handlers.WriteRequestBodyError(c, err)
		return
	}
	defer handlers.ReleaseRequestBody(c)

	if message := validateDecisionsRequest(raw); message != "" {
		writeDecisionsInvalidRequest(c, message)
		return
	}
	if ojson.GetBytes(raw, "stream").Exists() {
		if updated, errDelete := ojson.DeleteBytes(raw, "stream"); errDelete == nil {
			raw = updated
		}
	}
	model := strings.TrimSpace(ojson.GetBytes(raw, "model").String())
	entryProtocol, alt := h.decisionsExecutionRoute(model)

	c.Header("Content-Type", "application/json")
	ctx, cancel := h.GetContextWithCancel(h, c, c.Request.Context())
	stopKeepAlive := h.StartNonStreamingKeepAlive(c, ctx)
	resp, headers, errMsg := h.ExecuteWithAuthManager(ctx, entryProtocol, model, raw, alt)
	stopKeepAlive()
	if errMsg != nil {
		h.WriteErrorResponse(c, errMsg)
		cancel(errMsg.Error)
		return
	}
	handlers.WriteUpstreamHeaders(c.Writer.Header(), headers)
	c.Data(http.StatusOK, "application/json", resp)
	cancel(nil)
}
