package controllers_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"games-on-whales.github.io/direwolf/pkg/controllers"
	"games-on-whales.github.io/direwolf/pkg/wolfapi"
	"github.com/stretchr/testify/require"
)

func TestAgentReturnsSubscriptionFailure(t *testing.T) {
	// Given
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	agent := controllers.NewAgent(wolfapi.NewClient(server.URL, server.Client()))
	// When
	err := agent.Run(ctx)
	// Then
	require.Error(t, err)
	require.False(t, agent.Ready())
}

func TestAgentPreservesPausedSessionForResume(t *testing.T) {
	// Given
	var stopped atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/events":
			w.Header().Set("Content-Type", "text/event-stream")
			_, err := io.WriteString(w, "event: wolf::core::events::PauseStreamEvent\ndata: {\"session_id\":\"session-42\"}\n\n"+
				"event: wolf::core::events::PlugDeviceEvent\ndata: {\"session_id\":\"session-42\",\"udev_events\":[{\"DEVNAME\":\"/dev/input/event42\",\"MAJOR\":\"13\",\"MINOR\":\"106\"}]}\n\n")
			if err != nil {
				t.Error(err)
			}
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case "/api/v1/sessions/stop":
			stopped.Store(true)
			_, err := io.WriteString(w, `{"success":true}`)
			if err != nil {
				t.Error(err)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	agent := controllers.NewAgent(wolfapi.NewClient(server.URL, server.Client()))
	done := make(chan error, 1)
	// When
	go func() { done <- agent.Run(ctx) }()
	// Then
	require.Eventually(t, func() bool {
		w := httptest.NewRecorder()
		agent.ServeInputDevices(w, httptest.NewRequest(http.MethodGet, "/input-devices", nil))
		if w.Code != http.StatusOK {
			return false
		}
		var result struct {
			Devices []controllers.InputDevice `json:"devices"`
		}
		return json.Unmarshal(w.Body.Bytes(), &result) == nil && len(result.Devices) == 1
	}, time.Second, time.Millisecond)
	require.False(t, stopped.Load(), "a pause must not destroy the Wolf session needed by /resume")
	select {
	case err := <-done:
		t.Fatalf("Run returned while the stream remained open: %v", err)
	default:
	}
	require.True(t, agent.Ready())
	cancel()
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("Run did not stop on cancellation")
	}
	require.False(t, agent.Ready())
}

func TestAgentReturnsErrorOnStreamClosure(t *testing.T) {
	// Given
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	agent := controllers.NewAgent(wolfapi.NewClient(server.URL, server.Client()))
	// When
	err := agent.Run(ctx)
	// Then
	require.Error(t, err)
	require.NoError(t, ctx.Err(), "stream closure must be detected before the deadline")
	require.False(t, agent.Ready())
}

func TestAgentIgnoresMalformedPauseEvent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, err := io.WriteString(w, "event: wolf::core::events::PauseStreamEvent\ndata: not-json\n\n")
		if err != nil {
			t.Error(err)
		}
		w.(http.Flusher).Flush()
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	agent := controllers.NewAgent(wolfapi.NewClient(server.URL, server.Client()))
	err := agent.Run(ctx)
	require.ErrorIs(t, err, controllers.ErrEventStreamClosed)
	require.False(t, agent.Ready())
}
