package openai

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/gin-gonic/gin"
	"github.com/klauspost/compress/zstd"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/auth/copilot"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v8/sdk/config"
)

const decisionsKeepAliveResponse = `{"model":"gpt-6-luna","answers":[{"type":"predicate","name":"urgent","probability":0.96}]}`

type decisionsKeepAliveExecutor struct {
	started chan struct{}
	release <-chan struct{}
	err     error
}

func (*decisionsKeepAliveExecutor) Identifier() string { return copilot.Provider }

func (e *decisionsKeepAliveExecutor) Execute(ctx context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	close(e.started)
	select {
	case <-ctx.Done():
		return coreexecutor.Response{}, ctx.Err()
	case <-e.release:
	}
	if e.err != nil {
		return coreexecutor.Response{}, e.err
	}
	return coreexecutor.Response{Payload: []byte(decisionsKeepAliveResponse)}, nil
}

func (*decisionsKeepAliveExecutor) ExecuteStream(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	return nil, errors.New("unexpected streaming execution")
}

func (*decisionsKeepAliveExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (*decisionsKeepAliveExecutor) CountTokens(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, errors.New("unexpected token count")
}

func (*decisionsKeepAliveExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("unexpected HTTP execution")
}

type decisionsKeepAliveRecorder struct {
	*httptest.ResponseRecorder
	flushed chan struct{}
	once    sync.Once
}

func (r *decisionsKeepAliveRecorder) Flush() {
	r.ResponseRecorder.Flush()
	r.once.Do(func() { close(r.flushed) })
}

func TestDecisionsNonStreamingKeepAlive(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, tc := range []struct {
		name     string
		interval int
		fail     bool
	}{
		{name: "enabled success", interval: 1},
		{name: "enabled error", interval: 1, fail: true},
		{name: "disabled success"},
		{name: "disabled error", fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			release := make(chan struct{})
			executor := &decisionsKeepAliveExecutor{started: make(chan struct{}), release: release}
			if tc.fail {
				executor.err = errors.New("Decisions upstream failed")
			}
			manager := coreauth.NewManager(nil, nil, nil)
			manager.RegisterExecutor(executor)
			const native = "gpt-6-luna-decisions"
			const model = copilot.ModelPrefix + native
			auth := &coreauth.Auth{
				ID: t.Name(), Provider: copilot.Provider, Status: coreauth.StatusActive,
				CopilotCatalog: copilot.NewCatalog([]copilot.Model{{ID: native, Endpoints: []string{copilot.Decisions}}}, time.Now()),
			}
			if _, errRegister := manager.Register(ctx, auth); errRegister != nil {
				t.Fatalf("register auth: %v", errRegister)
			}
			registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: model, SourceModelID: model}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
			base := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{NonStreamKeepAliveInterval: tc.interval}, manager)
			handler := NewOpenAIAPIHandler(base)
			router := gin.New()
			router.POST(copilot.Decisions, handler.Decisions)
			request := httptest.NewRequest(http.MethodPost, copilot.Decisions, strings.NewReader(`{"model":"`+model+`","input":"urgent ticket","questions":[{"type":"predicate","name":"urgent","instructions":"Is it urgent?"}]}`)).WithContext(ctx)
			request.Header.Set("Content-Type", "application/json")
			recorder := &decisionsKeepAliveRecorder{ResponseRecorder: httptest.NewRecorder(), flushed: make(chan struct{})}
			done := make(chan struct{})
			go func() {
				defer close(done)
				router.ServeHTTP(recorder, request)
			}()
			t.Cleanup(func() {
				cancel()
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Error("Decisions handler did not stop after cancellation")
				}
			})
			select {
			case <-executor.started:
			case <-done:
				t.Fatalf("handler returned before execution: %s", recorder.Body.String())
			case <-time.After(5 * time.Second):
				t.Fatal("execution did not start")
			}
			if tc.interval > 0 {
				select {
				case <-recorder.flushed:
				case <-time.After(5 * time.Second):
					t.Fatal("missing keepalive while waiting for Decisions")
				}
			}
			close(release)
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("handler did not finish after upstream execution")
			}
			wantStatus := http.StatusOK
			if tc.fail && tc.interval == 0 {
				wantStatus = http.StatusInternalServerError
			}
			// A flushed keepalive commits HTTP 200, but upstream errors must remain JSON errors.
			if recorder.Code != wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", recorder.Code, wantStatus, recorder.Body.String())
			}
			if got := recorder.Result().Header.Get("Content-Type"); got != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", got)
			}
			body := recorder.Body.String()
			if strings.HasPrefix(body, "\n") != (tc.interval > 0) || !strings.HasSuffix(body, "}") {
				t.Errorf("unexpected keepalive framing: %q", body)
			}
			var result struct {
				Error *struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if errDecode := json.Unmarshal([]byte(body), &result); errDecode != nil {
				t.Fatalf("decode Decisions response: %v", errDecode)
			}
			if tc.fail {
				if result.Error == nil || !strings.Contains(result.Error.Message, "Decisions upstream failed") {
					t.Fatalf("upstream error was lost: %s", body)
				}
			} else if result.Error != nil || strings.TrimSpace(body) != decisionsKeepAliveResponse {
				t.Fatalf("unexpected Decisions response: %s", body)
			}
		})
	}
}

type decisionsCaptureExecutor struct {
	provider     string
	alt          string
	sourceFormat string
	payload      []byte
	calls        int
}

func (e *decisionsCaptureExecutor) Identifier() string {
	if e.provider != "" {
		return e.provider
	}
	return "codex"
}

func (e *decisionsCaptureExecutor) Execute(_ context.Context, _ *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
	e.calls++
	e.alt = opts.Alt
	e.sourceFormat = opts.SourceFormat.String()
	e.payload = append([]byte(nil), req.Payload...)
	return coreexecutor.Response{Payload: []byte(`{"ok":true}`)}, nil
}

func (e *decisionsCaptureExecutor) ExecuteStream(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	return nil, errors.New("not implemented")
}

func (e *decisionsCaptureExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (e *decisionsCaptureExecutor) CountTokens(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, errors.New("not implemented")
}

func (e *decisionsCaptureExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("not implemented")
}

func newDecisionsTestHandler(t *testing.T, executor *decisionsCaptureExecutor, authID string) *OpenAIAPIHandler {
	t.Helper()
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor)
	auth := &coreauth.Auth{ID: authID, Provider: executor.Identifier(), Status: coreauth.StatusActive}
	if _, err := manager.Register(context.Background(), auth); err != nil {
		t.Fatalf("Register auth: %v", err)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: "gpt-6-luna"}})
	t.Cleanup(func() {
		registry.GetGlobalRegistry().UnregisterClient(auth.ID)
	})
	return NewOpenAIAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager))
}

func TestOpenAIDecisionsExecute(t *testing.T) {
	gin.SetMode(gin.TestMode)
	executor := &decisionsCaptureExecutor{}
	h := newDecisionsTestHandler(t, executor, "decisions-auth-execute")
	router := gin.New()
	router.POST("/v1/decisions", h.Decisions)

	body := `{"model":"gpt-6-luna","input":"I was charged twice.","questions":[{"type":"choice","id":"department"}]}`
	req := httptest.NewRequest(http.MethodPost, "/v1/decisions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, req)

	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", resp.Code, resp.Body.String())
	}
	if executor.calls != 1 {
		t.Fatalf("calls = %d, want 1", executor.calls)
	}
	if executor.alt != "decisions" {
		t.Fatalf("alt = %q", executor.alt)
	}
	if executor.sourceFormat != "openai-response" {
		t.Fatalf("source format = %q", executor.sourceFormat)
	}
	if ojson.GetBytes(executor.payload, "questions.0.id").String() != "department" {
		t.Fatalf("questions not forwarded: %s", executor.payload)
	}
	if strings.TrimSpace(resp.Body.String()) != `{"ok":true}` {
		t.Fatalf("body = %s", resp.Body.String())
	}
}

func TestOpenAIDecisionsPassthroughSkipsProvidersWithoutPassthrough(t *testing.T) {
	gin.SetMode(gin.TestMode)
	compat := &decisionsCaptureExecutor{provider: "openai-compatible-zz"}
	chat := &decisionsCaptureExecutor{provider: "claude"}
	h := newDecisionsTestHandler(t, compat, "decisions-auth-mixed-compat")
	h.AuthManager.RegisterExecutor(chat)
	chatAuth := &coreauth.Auth{ID: "decisions-auth-mixed-claude", Provider: chat.Identifier(), Status: coreauth.StatusActive}
	if _, err := h.AuthManager.Register(context.Background(), chatAuth); err != nil {
		t.Fatalf("Register auth: %v", err)
	}
	registry.GetGlobalRegistry().RegisterClient(chatAuth.ID, chatAuth.Provider, []*registry.ModelInfo{{ID: "gpt-6-luna"}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(chatAuth.ID) })
	router := gin.New()
	router.POST("/v1/decisions", h.Decisions)

	for range 4 {
		req := httptest.NewRequest(http.MethodPost, "/v1/decisions", strings.NewReader(`{"model":"gpt-6-luna","input":"hi","questions":[{"type":"predicate","id":"q"}]}`))
		req.Header.Set("Content-Type", "application/json")
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		if resp.Code != http.StatusOK {
			t.Fatalf("status = %d, body=%s", resp.Code, resp.Body.String())
		}
	}
	if compat.calls != 4 || compat.alt != handlers.DecisionsPassthroughAlt || chat.calls != 0 {
		t.Fatalf("compatible calls=%d alt=%q, claude calls=%d", compat.calls, compat.alt, chat.calls)
	}
}

func TestOpenAIDecisionsRejectsStreamAndMissingQuestions(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := []struct {
		name string
		body string
		want string
	}{
		{name: "stream", body: `{"model":"gpt-6-luna","input":"hi","stream":true,"questions":[{"type":"predicate"}]}`, want: "Streaming is not supported"},
		{name: "questions", body: `{"model":"gpt-6-luna","input":"hi","questions":[]}`, want: "questions"},
		{name: "input", body: `{"model":"gpt-6-luna","questions":[{"type":"predicate"}]}`, want: "input"},
		{name: "model", body: `{"input":"hi","questions":[{"type":"predicate"}]}`, want: "model"},
		{name: "json", body: `[]`, want: "Invalid JSON body"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			executor := &decisionsCaptureExecutor{}
			h := newDecisionsTestHandler(t, executor, "decisions-auth-"+tc.name)
			router := gin.New()
			router.POST("/v1/decisions", h.Decisions)
			req := httptest.NewRequest(http.MethodPost, "/v1/decisions", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			resp := httptest.NewRecorder()
			router.ServeHTTP(resp, req)
			if resp.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, body=%s", resp.Code, resp.Body.String())
			}
			if executor.calls != 0 {
				t.Fatalf("executor calls = %d, want 0", executor.calls)
			}
			if !strings.Contains(resp.Body.String(), tc.want) {
				t.Fatalf("body = %s, want substring %q", resp.Body.String(), tc.want)
			}
		})
	}
}

func TestOpenAIDecisionsDecodesZstdRequestBody(t *testing.T) {
	gin.SetMode(gin.TestMode)
	executor := &decisionsCaptureExecutor{}
	h := newDecisionsTestHandler(t, executor, "decisions-auth-zstd")
	router := gin.New()
	router.POST("/v1/decisions", h.Decisions)

	var compressed bytes.Buffer
	encoder, err := zstd.NewWriter(&compressed)
	if err != nil {
		t.Fatalf("zstd.NewWriter: %v", err)
	}
	if _, errWrite := encoder.Write([]byte(`{"model":"gpt-6-luna","input":"hello","questions":[{"type":"score","id":"q"}]}`)); errWrite != nil {
		t.Fatalf("zstd write: %v", errWrite)
	}
	if errClose := encoder.Close(); errClose != nil {
		t.Fatalf("zstd close: %v", errClose)
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/decisions", bytes.NewReader(compressed.Bytes()))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "zstd")
	resp := httptest.NewRecorder()
	router.ServeHTTP(resp, req)
	if resp.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", resp.Code, resp.Body.String())
	}
	if executor.calls != 1 || executor.alt != "decisions" {
		t.Fatalf("calls=%d alt=%q", executor.calls, executor.alt)
	}
}
