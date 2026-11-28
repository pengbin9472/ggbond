//go:build unit

package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

const geminiChatDisconnectRequest = `{"model":"gemini-3-flash-preview","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi"}]}`

// Usage is deliberately in a separate event after the finish reason. A failed
// client write must not discard this last, cumulative report from the upstream.
const geminiChatLateUsageStream = `data: {"candidates":[{"content":{"parts":[{"text":"thinking","thought":true}]}}]}

data: {"candidates":[{"content":{"parts":[{"text":"hello"}]}}],"usageMetadata":{"promptTokenCount":20,"candidatesTokenCount":1,"cachedContentTokenCount":8}}

data: {"candidates":[{"content":{"parts":[{"functionCall":{"name":"lookup","args":{"id":1}}}]},"finishReason":"STOP"}]}

data: {"usageMetadata":{"promptTokenCount":20,"candidatesTokenCount":40,"thoughtsTokenCount":5,"cachedContentTokenCount":8,"totalTokenCount":65}}

`

func TestGeminiChatDisconnectDrainsFinalUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, marker := range []string{`"role":"assistant"`, `"reasoning_content"`, `"content":"hello"`, `"tool_calls"`} {
		t.Run(marker, func(t *testing.T) {
			writer := &disconnectOnMarkerResponseWriter{ResponseRecorder: httptest.NewRecorder(), marker: marker}
			c, _ := gin.CreateTestContext(writer)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			svc, upstream := newGeminiVertexAPIKeyTestService()
			upstream.response = &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
				Body:       io.NopCloser(strings.NewReader(geminiChatLateUsageStream)),
			}

			result, err := svc.ForwardAsChatCompletions(c.Request.Context(), c, geminiVertexAPIKeyTestAccount(""), []byte(geminiChatDisconnectRequest))
			require.NoError(t, err)
			require.True(t, writer.failed, "test must actually encounter the failed write")
			require.NotNil(t, result)
			require.True(t, result.ClientDisconnect)
			require.Equal(t, 12, result.Usage.InputTokens)
			require.Equal(t, 8, result.Usage.CacheReadInputTokens)
			require.Equal(t, 45, result.Usage.OutputTokens)
			require.Equal(t, 1, upstream.calls, "disconnect must not retry an already generating request")
			require.Zero(t, writer.writesAfterError)
			require.Zero(t, writer.flushesAfterError)
		})
	}
}

func TestGeminiChatCanceledClientStillDrainsFinalUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx)
	svc, upstream := newGeminiVertexAPIKeyTestService()
	upstream.response = &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(geminiChatLateUsageStream)),
	}

	result, err := svc.ForwardAsChatCompletions(ctx, c, geminiVertexAPIKeyTestAccount(""), []byte(geminiChatDisconnectRequest))
	require.NoError(t, err)
	require.True(t, result.ClientDisconnect)
	require.Equal(t, 45, result.Usage.OutputTokens)
	require.Empty(t, recorder.Body.String(), "no writes to an already canceled client")
}

func TestGeminiChatWriteFailureDrainIsBoundedWithoutClientContextCancellation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, withUsage := range []bool{false, true} {
		name := "no usage"
		stream := geminiAbortTextChunk
		if withUsage {
			name = "partial usage"
			stream = geminiAbortUsageChunk
		}
		t.Run(name, func(t *testing.T) {
			writer := &disconnectOnMarkerResponseWriter{ResponseRecorder: httptest.NewRecorder(), marker: `"content":`}
			c, _ := gin.CreateTestContext(writer)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
			svc, upstream := newGeminiVertexAPIKeyTestService()
			svc.cfg.Gateway.GeminiUpstreamDrainTimeout = 1
			reader, pipeWriter := io.Pipe()
			t.Cleanup(func() { _ = reader.Close(); _ = pipeWriter.Close() })
			upstream.response = &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: reader}
			go func() { _, _ = io.WriteString(pipeWriter, stream) }()

			type outcome struct {
				result *ForwardResult
				err    error
			}
			done := make(chan outcome, 1)
			go func() {
				result, err := svc.ForwardAsChatCompletions(c.Request.Context(), c, geminiVertexAPIKeyTestAccount(""), []byte(geminiChatDisconnectRequest))
				done <- outcome{result, err}
			}()
			select {
			case got := <-done:
				require.True(t, writer.failed)
				require.NoError(t, c.Request.Context().Err())
				if withUsage {
					require.NoError(t, got.err)
					require.True(t, got.result.ClientDisconnect)
					require.Equal(t, 10, got.result.Usage.InputTokens)
					require.Equal(t, 2, got.result.Usage.OutputTokens)
				} else {
					require.Error(t, got.err, "no invented usage when the upstream never supplies any")
					require.Nil(t, got.result)
				}
				require.Zero(t, writer.writesAfterError)
				require.Zero(t, writer.flushesAfterError)
			case <-time.After(3 * time.Second):
				t.Fatal("disconnected stream exceeded its drain budget")
			}
		})
	}
}
