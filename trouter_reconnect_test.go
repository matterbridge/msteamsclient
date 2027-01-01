package msteamsclient

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func runTrouterKeepaliveTickTest(t *testing.T, ttlOffset, advanceBy time.Duration) error {
	t.Helper()

	conn := dialTestTrouterWSWithHandler(t, func(srvConn *websocket.Conn) {
		for {
			_, _, err := srvConn.ReadMessage()
			if err != nil {
				return
			}
		}
	})

	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	started := make(chan struct{})

	var (
		clockMu sync.Mutex
		once    sync.Once
		now     = base
	)

	nowFn := func() time.Time {
		clockMu.Lock()
		cur := now
		clockMu.Unlock()

		once.Do(func() { close(started) })

		return cur
	}

	c := New(Credentials{})
	c.wsConn = conn
	c.wsConnected.Store(true)

	sess := &trouterSession{
		wsConn:       conn,
		heartbeatSec: 30,
		expiresAt:    base.Add(ttlOffset),
		useRegistrar: true,
	}

	hbCh := make(chan time.Time, 1)
	activeCh := make(chan time.Time)
	done := make(chan struct{})

	go func() {
		defer close(done)

		c.runTrouterKeepaliveLoop(t.Context(), sess, hbCh, activeCh, nowFn, 30*time.Second)
	}()

	<-started

	clockMu.Lock()
	now = base.Add(advanceBy)
	clockMu.Unlock()

	hbCh <- nowFn()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for keepalive loop to exit")
	}

	return resolveTrouterReadError(sess, errors.New("use of closed network connection"))
}

func TestTrouterKeepaliveTTLRolloverAndSuspendGuard(t *testing.T) {
	t.Run("normal tick hitting TTL tags ErrRoutineReconnect", func(t *testing.T) {
		resolved := runTrouterKeepaliveTickTest(t, 10*time.Second, 15*time.Second)
		if !errors.Is(resolved, ErrRoutineReconnect) {
			t.Fatalf("expected ErrRoutineReconnect on TTL rollover, got %v", resolved)
		}
	})

	t.Run("TTL expiry after wall-clock suspend jump is not tagged routine", func(t *testing.T) {
		resolved := runTrouterKeepaliveTickTest(t, time.Hour, 2*time.Hour)
		if errors.Is(resolved, ErrRoutineReconnect) {
			t.Fatalf("expected non-routine error after suspend jump, got %v", resolved)
		}
	})

	t.Run("closeSessionWS does not tag cause after suspend watchdog already claimed socket", func(t *testing.T) {
		conn := dialTestTrouterWSWithHandler(t, func(srvConn *websocket.Conn) {
			for {
				_, _, err := srvConn.ReadMessage()
				if err != nil {
					return
				}
			}
		})

		c := New(Credentials{})
		c.wsConn = conn
		c.wsConnected.Store(true)

		sess := &trouterSession{wsConn: conn}

		claimed := c.claimSuspendWS()
		if claimed != conn {
			t.Fatalf("expected claimSuspendWS to return active conn, got %v", claimed)
		}

		if c.closeSessionWS(sess, ErrRoutineReconnect) {
			t.Fatal("expected closeSessionWS to return false after socket was already claimed")
		}

		resolved := resolveTrouterReadError(sess, errors.New("use of closed network connection"))
		if errors.Is(resolved, ErrRoutineReconnect) {
			t.Fatalf("expected non-routine error after suspend claim, got %v", resolved)
		}
	})
}

func TestTrouterRoutineReconnectClassification(t *testing.T) {
	t.Run("Socket.IO packet 0 returns ErrRoutineReconnect", func(t *testing.T) {
		conn := dialTestTrouterWSWithHandler(t, func(srvConn *websocket.Conn) {
			_ = srvConn.WriteMessage(websocket.TextMessage, []byte("0::"))
		})

		c := New(Credentials{})
		sess := &trouterSession{wsConn: conn, heartbeatSec: 30}

		err := c.readTrouterLoop(t.Context(), sess)
		err = resolveTrouterReadError(sess, err)

		if !errors.Is(err, ErrRoutineReconnect) {
			t.Fatalf("expected ErrRoutineReconnect for Socket.IO disconnect packet 0, got %v", err)
		}
	})

	t.Run("clean Going Away and Service Restart WS closes wrap ErrRoutineReconnect", func(t *testing.T) {
		for _, code := range []int{websocket.CloseGoingAway, websocket.CloseServiceRestart} {
			conn := dialTestTrouterWSWithHandler(t, func(srvConn *websocket.Conn) {
				_ = srvConn.WriteControl(
					websocket.CloseMessage,
					websocket.FormatCloseMessage(code, "edge recycle"),
					time.Now().Add(time.Second),
				)
			})

			c := New(Credentials{})
			sess := &trouterSession{wsConn: conn, heartbeatSec: 30}

			err := c.readTrouterLoop(t.Context(), sess)
			err = resolveTrouterReadError(sess, err)

			if !errors.Is(err, ErrRoutineReconnect) {
				t.Fatalf("close code %d: expected ErrRoutineReconnect, got %v", code, err)
			}

			closeErr, ok := errors.AsType[*websocket.CloseError](err)
			if !ok || closeErr.Code != code {
				t.Fatalf("close code %d: expected wrapped *websocket.CloseError, got %v", code, err)
			}
		}
	})

	t.Run("abnormal close and generic errors are not tagged routine", func(t *testing.T) {
		abrupt := &websocket.CloseError{Code: websocket.CloseAbnormalClosure, Text: "unexpected EOF"}
		if errors.Is(resolveTrouterReadError(nil, abrupt), ErrRoutineReconnect) {
			t.Fatal("CloseAbnormalClosure must not be classified as ErrRoutineReconnect")
		}

		if errors.Is(resolveTrouterReadError(nil, errors.New("read timeout")), ErrRoutineReconnect) {
			t.Fatal("generic error must not be classified as ErrRoutineReconnect")
		}

		if resolveTrouterReadError(nil, nil) != nil {
			t.Fatal("expected nil error to remain nil")
		}
	})
}
