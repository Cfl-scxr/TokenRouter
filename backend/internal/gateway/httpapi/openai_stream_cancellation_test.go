package httpapi

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	billingcore "github.com/TokenFlux/TokenRouter/internal/billing"
	gatewayprovider "github.com/TokenFlux/TokenRouter/internal/gateway/provider"
	providercore "github.com/TokenFlux/TokenRouter/internal/provider"
	"github.com/TokenFlux/TokenRouter/internal/routing/capability"
)

// TestOpenAIStreamCompletionEndsAttemptWithoutUpstreamClose delivers a complete
// terminal frame and then holds the upstream body open.
// The attempt must finish from the completion frame alone, retain terminal
// usage, and never append an idle-timeout failure after success.
func TestOpenAIStreamCompletionEndsAttemptWithoutUpstreamClose(t *testing.T) {
	for _, tc := range []struct {
		name   string
		guard  int
		idle   int
		failed bool
	}{
		{name: "synchronous_reader"},
		{name: "guarded_reader", guard: 3},
		{name: "timed_reader", guard: 3, idle: 1},
		{name: "writer_disconnected", failed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := newResponsesFixture(responsesFixtureInputs{options: &responsesFixtureOptions{Response: OpenAIResponseOptions{
				OpenAIFirstOutputTimeoutSeconds: tc.guard, StreamDataIntervalTimeout: tc.idle, MaxLineSize: OpenAIResponseDefaultMaxLineSize,
			}}})
			reader, writer := io.Pipe()
			defer func() { _ = reader.Close() }()
			stop := make(chan struct{})
			defer close(stop)
			go func() {
				defer func() { _ = writer.Close() }()
				_, _ = io.WriteString(writer, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"OK\"}\n\n")
				_, _ = io.WriteString(writer, "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_audit\",\"status\":\"completed\",\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n")
				// Hold the connection open: only the completion frame may end the attempt.
				select {
				case <-stop:
				case <-time.After(2500 * time.Millisecond):
				}
			}()
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			if tc.failed {
				c.Writer = streamAuditFailingWriter{c.Writer}
			}
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			start := time.Now()
			result, err := svc.Output.ReadStreamObservation(c.Request.Context(), &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: reader}, c,
				&gatewayprovider.ExecutionProvider{Record: providercore.Record{LoadLocation: time.LoadLocation, ID: 1, Platform: capability.PlatformOpenAI}}, start, "model", "model", "")
			require.NoError(t, err)
			require.NotNil(t, result)
			require.NotNil(t, result.Usage)
			require.Equal(t, 1, result.Usage.InputTokens)
			require.Equal(t, 1, result.Usage.OutputTokens)
			require.Less(t, time.Since(start), 500*time.Millisecond)
			require.NotContains(t, rec.Body.String(), "stream_timeout")
		})
	}
}

// TestOpenAIStreamCallerCancellationClosesBodyWithoutPenalty cancels the caller
// context after partial output.
// The attempt must return the caller cause promptly, release the upstream body,
// avoid injected stream-error frames, and leave the provider channel eligible.
func TestOpenAIStreamCallerCancellationClosesBodyWithoutPenalty(t *testing.T) {
	for _, guard := range []int{0, 3} {
		t.Run(map[int]string{0: "synchronous_reader", 3: "guarded_reader"}[guard], func(t *testing.T) {
			svc := newResponsesFixture(responsesFixtureInputs{options: &responsesFixtureOptions{Response: OpenAIResponseOptions{
				OpenAIFirstOutputTimeoutSeconds: guard, MaxLineSize: OpenAIResponseDefaultMaxLineSize,
			}}})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil).WithContext(ctx)
			provider := &gatewayprovider.ExecutionProvider{Record: providercore.Record{LoadLocation: time.LoadLocation, ID: 9087101, Platform: capability.PlatformOpenAI, Type: capability.ProviderTypeOAuth}}
			reader, writer := io.Pipe()
			body := &firstOutputCloseTrackingBody{ReadCloser: reader, closed: make(chan struct{})}
			defer func() { _ = reader.Close() }()
			stop := make(chan struct{})
			defer close(stop)
			go func() {
				defer func() { _ = writer.Close() }()
				_, _ = io.WriteString(writer, "data: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n")
				time.Sleep(50 * time.Millisecond)
				cancel()
				select {
				case <-stop:
				case <-time.After(2500 * time.Millisecond):
				}
			}()
			start := time.Now()
			result, err := svc.Output.ReadStreamObservation(ctx, &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: body}, c, provider, start, "model", "model", "")
			require.Less(t, time.Since(start), 500*time.Millisecond)
			require.Error(t, err)
			require.ErrorIs(t, err, context.Canceled)
			require.NotNil(t, result)
			require.NotContains(t, rec.Body.String(), "stream_timeout")
			require.NotContains(t, rec.Body.String(), "stream_read_error")
			select {
			case <-body.closed:
			default:
				t.Fatal("caller cancellation did not close the upstream body")
			}
			compatible, reason := selectionDiagnosticForStreamTest(t, svc, provider)
			if !compatible || reason != "" {
				t.Fatalf("caller cancellation penalized the channel: %s", reason)
			}
		})
	}
}

// streamAuditFailingWriter rejects every write so the attempt observes a
// downstream write failure while upstream stays open.
type streamAuditFailingWriter struct{ gin.ResponseWriter }

// Write reports a closed pipe for every attempted client write.
func (w streamAuditFailingWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

// TestOpenAIForwardCallerCancellationInterruptsHeaderWait cancels the caller
// context while response headers are still pending.
// Streaming forwarding must return the caller cause promptly instead of waiting
// for the first-output guard.
func TestOpenAIForwardCallerCancellationInterruptsHeaderWait(t *testing.T) {
	upstream := &blockingOpenAIResponseHeaderUpstream{canceled: make(chan struct{})}
	svc := newResponsesFixture(responsesFixtureInputs{options: &responsesFixtureOptions{Response: OpenAIResponseOptions{
		OpenAIFirstOutputTimeoutSeconds: 1, MaxLineSize: OpenAIResponseDefaultMaxLineSize,
	}}, transport: upstream})
	body := []byte(`{"model":"gpt-5.5","stream":true,"reasoning":{"effort":"low"},"input":"synthetic cancellation diagnostic"}`)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body)).WithContext(ctx)
	provider := &gatewayprovider.ExecutionProvider{Record: providercore.Record{LoadLocation: time.LoadLocation, ID: 1, Name: "audit", Platform: capability.PlatformOpenAI, Type: capability.ProviderTypeOAuth, Status: billingcore.StatusActive, Schedulable: true, Concurrency: 1, Credentials: map[string]any{"access_token": "synthetic-not-a-secret", "chatgpt_account_id": "synthetic"}}}
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	_, err := svc.Forward(ctx, c, provider, body)
	require.Less(t, time.Since(start), 500*time.Millisecond)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, strings.Contains(rec.Body.String(), "stream_timeout"))
	select {
	case <-upstream.canceled:
	default:
		t.Fatal("caller cancellation did not cancel the upstream request context")
	}
}
