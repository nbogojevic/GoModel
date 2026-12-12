package server

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/enterpilot/gomodel/internal/core"
	"github.com/enterpilot/gomodel/internal/echotest"
	"github.com/enterpilot/gomodel/internal/requestlog"
	"github.com/enterpilot/gomodel/internal/streaming"
	"github.com/enterpilot/gomodel/internal/virtualmodels"
)

func TestVirtualResponseModel(t *testing.T) {
	const primary, backup = "vendor-a/model-x", "vendor-b/model-y"
	catalog := &aliasesTestCatalog{
		supported:     map[string]bool{primary: true, backup: true},
		providerTypes: map[string]string{primary: "vendor-a", backup: "vendor-b"},
	}
	service, err := virtualmodels.NewService(newAliasesTestStore(
		virtualmodels.VirtualModel{Source: "duboko", Targets: []virtualmodels.Target{{Model: "inner"}}, Enabled: true},
		virtualmodels.VirtualModel{Source: "inner", Strategy: virtualmodels.StrategyFailover, Targets: []virtualmodels.Target{{Model: primary}, {Model: backup}}, Enabled: true},
	), catalog, true)
	require.NoError(t, err)
	require.NoError(t, service.Refresh(t.Context()))

	for _, stream := range []bool{false, true} {
		for _, tt := range []struct {
			name, requested, want    string
			enabled, failover, cache bool
		}{
			{name: "off", requested: "duboko", want: "model-x"},
			{name: "direct", requested: primary, want: "model-x", enabled: true},
			{name: "chained alias and cache hit", requested: "duboko", want: "duboko", enabled: true, cache: true},
			{name: "failover", requested: "duboko", want: "duboko", enabled: true, failover: true},
		} {
			t.Run(fmt.Sprintf("%s/stream=%t", tt.name, stream), func(t *testing.T) {
				provider := &failoverProvider{
					supportedModels: catalog.providerTypes,
					chatResponses: map[string]*core.ChatResponse{
						primary: aliasTestResponse("model-x"),
						backup:  aliasTestResponse("model-y"),
					},
					chatStreams: map[string]string{
						primary: aliasTestStream("model-x"),
						backup:  aliasTestStream("model-y"),
					},
				}
				if tt.failover {
					provider.chatErrors = map[string]error{primary: core.NewProviderError("vendor-a", http.StatusServiceUnavailable, "unavailable", nil)}
				}
				logger := &capturingRequestLogger{config: requestlog.Config{Enabled: true}}
				cfg := &Config{
					ModelResolver: service, FailoverResolver: service, RequestLogger: logger,
					ResponseModelUseVirtualID: tt.enabled,
				}
				if tt.cache {
					cachedResponses(t)(cfg)
					t.Cleanup(func() { require.NoError(t, cfg.ResponseCacheMiddleware.Close()) })
				}
				srv := New(provider, cfg)
				body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}],"stream":%t}`, tt.requested, stream)
				reply := postJSON(t, srv, "/v1/chat/completions", body)
				require.Equal(t, http.StatusOK, reply.Code, reply.Body.String())
				if stream {
					assert.Equal(t, aliasTestStream(tt.want), reply.Body.String())
				} else {
					assert.Equal(t, tt.want, echotest.Decode[core.ChatResponse](t, reply).Model)
				}
				require.Len(t, logger.entries, 1)
				if tt.failover {
					assert.Equal(t, []string{primary, backup}, provider.chatCalls)
					assert.Equal(t, backup, logger.entries[0].ResolvedModel)
					return
				}
				assert.Equal(t, primary, logger.entries[0].ResolvedModel)
				if tt.cache {
					require.Eventually(t, func() bool {
						hit := postJSON(t, srv, "/v1/chat/completions", body)
						return hit.Header().Get("X-Cache") != "" && hit.Body.String() == reply.Body.String()
					}, 2*time.Second, 5*time.Millisecond)
				} else {
					assert.Equal(t, []string{primary}, provider.chatCalls)
				}
			})
		}
	}
}

func aliasTestResponse(model string) *core.ChatResponse {
	return &core.ChatResponse{
		ID: "completion", Object: "chat.completion", Model: model,
		Choices: []core.Choice{{Message: core.ResponseMessage{Role: "assistant", Content: "ok"}, FinishReason: "stop"}},
	}
}

func aliasTestStream(model string) string {
	return fmt.Sprintf("data: {\"id\":\"chunk\",\"model\":%q,\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n", model)
}

func TestVirtualResponseModel_JSONPreservesFields(t *testing.T) {
	const input = `  {"model":"backend","choices":[{"delta":{"tool_calls":[{"function":{"arguments":"backend"}}]}}],"usage":{"total_tokens":9007199254740993},"m\u006fdel":"backend"}`
	data, err := rewriteChatReplyModel([]byte(input), `"duboko"`)
	require.NoError(t, err)
	assert.Equal(t, `  {"model":"duboko","choices":[{"delta":{"tool_calls":[{"function":{"arguments":"backend"}}]}}],"usage":{"total_tokens":9007199254740993},"m\u006fdel":"duboko"}`, string(data))

	const noModel = `{"error":{"message":"unavailable"}}`
	data, err = rewriteChatReplyModel([]byte(noModel), `"duboko"`)
	require.NoError(t, err)
	assert.Equal(t, noModel, string(data))
}

func TestVirtualResponseModel_FragmentedSSE(t *testing.T) {
	const head = ": keep-alive\r\n\r\nid: 12\r\ndata: {\"model\":\"back"
	const tail = "end\",\r\ndata: \"nested\":{\"model\":\"leave alone\"}}\r\n\r\ndata: [DONE]\r\n\r\n"
	c, rec := echotest.Post(t, "/v1/chat/completions", `{}`)
	attachTestVirtualPath(c)
	handler := withVirtualResponseModel(func(c *echo.Context) error {
		w := c.Response()
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, err := w.Write([]byte(head))
		require.NoError(t, err)
		assert.Equal(t, ": keep-alive\r\n\r\n", rec.Body.String(), "complete events need not wait for EOF")
		_, err = w.Write([]byte(tail))
		return err
	})
	require.NoError(t, handler(c))
	assert.Equal(t, strings.Replace(head+tail, `"backend"`, `"duboko"`, 1), rec.Body.String())
}

func TestVirtualResponseModel_OversizedEventDoesNotLeak(t *testing.T) {
	c, rec := echotest.Post(t, "/v1/chat/completions", `{}`)
	attachTestVirtualPath(c)
	w := &virtualResponseModelWriter{ResponseWriter: rec, context: c}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	w.events = &streaming.EventScanner{MaxEventBytes: 16}
	_, err := w.Write([]byte("data: {\"model\":\"backend\"}\n\n"))
	require.ErrorIs(t, err, errUnreadableChatReply)
	assert.Empty(t, rec.Body.String())
}

func attachTestVirtualPath(c *echo.Context) {
	req := c.Request()
	c.SetRequest(req.WithContext(core.WithWorkflow(req.Context(), &core.Workflow{
		Resolution: &core.RequestModelResolution{VirtualModelID: "duboko"},
	})))
}
