package server

import (
	"context"
	"testing"
	"time"
)

func TestServerCloseCancelsOwnedContext(t *testing.T) {
	skipWithoutDSN(t)
	t.Setenv("ARTEX_EVENT_BUS", "memory")
	for _, mode := range []string{ModeAll, ModeAPI, ModeWorker} {
		t.Run(mode, func(t *testing.T) {
			parent, cancelParent := context.WithCancel(context.Background())
			defer cancelParent()
			m, err := NewManager(t.TempDir(), "")
			if err != nil {
				t.Fatal(err)
			}
			defer m.Close()
			s := NewRuntime(parent, m, t.TempDir(), m.dir, t.TempDir(), Runtime{Mode: mode})
			closed := make(chan struct{})
			go func() {
				s.Close()
				close(closed)
			}()
			select {
			case <-closed:
			case <-time.After(5 * time.Second):
				// Release a broken implementation before reporting the regression.
				cancelParent()
				<-closed
				t.Fatal("Close waited for the caller to cancel its parent context")
			}
			if parent.Err() != nil {
				t.Fatal("Close canceled the caller's context")
			}
			if s.ctx.Err() == nil {
				t.Fatal("Close left the server context active")
			}
			// Manager.Close also invokes this path; repeated calls must be safe.
			s.Close()
		})
	}
}
