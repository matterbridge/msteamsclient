package msteamsclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestFormatSocketIOAckAndEventFrameReply(t *testing.T) {
	if got := formatSocketIOAck("42+"); got != "6:::42+[]" {
		t.Fatalf("expected 6:::42+[], got %q", got)
	}

	if got := formatSocketIOAck("42"); got != "6:::42" {
		t.Fatalf("expected 6:::42, got %q", got)
	}

	received := make(chan string, 4)

	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}

		defer ws.Close()

		for {
			_, data, readErr := ws.ReadMessage()
			if readErr != nil {
				return
			}

			received <- string(data)
		}
	}))
	defer srv.Close()

	wsURL := "ws" + srv.URL[len("http"):]

	conn, resp, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}

	if err != nil {
		t.Fatalf("dial test ws: %v", err)
	}

	defer conn.Close()

	c := New(Credentials{})
	sess := &trouterSession{wsConn: conn, connectedAt: time.Now()}

	err = c.handleSocketIOFrame(t.Context(), sess, `5:7+::{"name":"trouter.message_loss","args":[{"droppedIndicators":[{"tag":"messaging","etag":"e1"}]}]}`)
	if err != nil {
		t.Fatalf("handleSocketIOFrame (with +): %v", err)
	}

	err = c.handleSocketIOFrame(t.Context(), sess, `5:8::{"name":"trouter.connected","args":[{"ttl":100}]}`)
	if err != nil {
		t.Fatalf("handleSocketIOFrame (without +): %v", err)
	}

	want := []string{"6:::7+[]", "6:::8"}
	for i, exp := range want {
		select {
		case got := <-received:
			if got != exp {
				t.Fatalf("ack %d: got %q, want %q", i, got, exp)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for ack %d (%q)", i, exp)
		}
	}
}

func TestTrouterMessageLossGraceDedupAndMidSessionResync(t *testing.T) {
	var convFetches atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		convFetches.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"conversations": []any{}})
	}))
	defer srv.Close()

	var (
		clockMu sync.Mutex
		now     = time.Date(2027, 1, 2, 7, 0, 0, 0, time.UTC)
	)

	c := New(Credentials{})
	c.httpClient = srv.Client()
	c.watchdogClock = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()

		return now
	}

	c.authMu.Lock()
	c.tokenState = TokenState{
		SkypeToken:       "skype-tok",
		SkypeTokenExpiry: time.Now().Add(time.Hour),
		Endpoints: RegionEndpoints{
			ChatService: srv.URL,
		},
	}
	c.authMu.Unlock()

	wsConnectCh := make(chan struct{}, 4)
	c.OnWsConnect = func() {
		wsConnectCh <- struct{}{}
	}

	sess := &trouterSession{connectedAt: now}
	lossFrame1 := `{"name":"trouter.message_loss","args":[{"droppedIndicators":[{"tag":"messaging","etag":"t1"},{"tag":"","etag":"t0"}]}]}`
	lossFrame1Reordered := `{"name":"trouter.message_loss","args":[{"droppedIndicators":[{"tag":"","etag":"t0"},{"tag":"messaging","etag":"t1"}]}]}`
	lossFrame2 := `{"name":"trouter.message_loss","args":[{"droppedIndicators":[{"tag":"messaging","etag":"t2"}]}]}`
	lossFrame3 := `["trouter.message_loss",{"droppedIndicators":[{"tag":"messaging","etag":"t3"}]}]`

	// 1. Post-connect burst within grace window does not trigger resync.
	c.handleSocketIOEvent(t.Context(), sess, lossFrame1)
	c.handleSocketIOEvent(t.Context(), sess, lossFrame1Reordered)
	c.wg.Wait()

	if got := convFetches.Load(); got != 0 {
		t.Fatalf("expected 0 resyncs during post-connect grace window, got %d", got)
	}

	// 2. Advance past post-connect grace window; identical etag within dedup window is still ignored.
	clockMu.Lock()
	now = now.Add(45 * time.Second)
	clockMu.Unlock()

	c.handleSocketIOEvent(t.Context(), sess, lossFrame1)
	c.wg.Wait()

	if got := convFetches.Load(); got != 0 {
		t.Fatalf("expected duplicate etag within dedup window to be ignored, got %d fetches", got)
	}

	// 3. New mid-session message_loss triggers UpdateChannels + OnWsConnect.
	c.handleSocketIOEvent(t.Context(), sess, lossFrame2)
	c.wg.Wait()

	if got := convFetches.Load(); got != 1 {
		t.Fatalf("expected 1 UpdateChannels resync on mid-session message_loss, got %d", got)
	}

	select {
	case <-wsConnectCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnWsConnect after mid-session message_loss")
	}

	// 4. Another distinct etag within cooldown does not trigger a second resync.
	clockMu.Lock()
	now = now.Add(5 * time.Second)
	clockMu.Unlock()

	c.handleSocketIOEvent(t.Context(), sess, lossFrame3)
	c.wg.Wait()

	if got := convFetches.Load(); got != 1 {
		t.Fatalf("expected resync suppressed during cooldown, got %d", got)
	}

	// 5. After cooldown + fresh etag (Socket.IO v4 array format), resync triggers again.
	clockMu.Lock()
	now = now.Add(trouterMessageLossCooldown + time.Second)
	clockMu.Unlock()

	c.handleSocketIOEvent(t.Context(), sess, `["trouter.message_loss",{"droppedIndicators":[{"tag":"messaging","etag":"t4"}]}]`)
	c.wg.Wait()

	if got := convFetches.Load(); got != 2 {
		t.Fatalf("expected second resync after cooldown expired, got %d", got)
	}

	select {
	case <-wsConnectCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for second OnWsConnect")
	}

	// 6. Canceled context skips resync cleanly and resets msgLossResyncing.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	clockMu.Lock()
	now = now.Add(trouterMessageLossCooldown + time.Second)
	clockMu.Unlock()

	c.handleSocketIOEvent(canceledCtx, sess, `{"name":"trouter.message_loss","args":[{"droppedIndicators":[{"tag":"messaging","etag":"t5"}]}]}`)
	c.wg.Wait()

	if got := convFetches.Load(); got != 2 {
		t.Fatalf("expected no resync on canceled ctx, got %d", got)
	}
}
