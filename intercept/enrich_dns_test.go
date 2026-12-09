package intercept

import (
	"context"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

func TestLookupAllowedRequiresApproval(t *testing.T) {
	g := newGate(t)
	if err := LookupAllowed(nil, "app.example.com"); err == nil || !strings.Contains(err.Error(), TargetGateUnavailable) {
		t.Fatalf("nil context: %v", err)
	}
	if err := LookupAllowed(context.Background(), "app.example.com"); err == nil {
		t.Fatal("a lookup without a target scope must be refused")
	}
	off := g.scope
	off.Enabled = func() bool { return false }
	if err := LookupAllowed(WithTargetScope(context.Background(), off), "app.example.com"); err != nil {
		t.Fatalf("gate off: %v", err)
	}
	if err := LookupAllowed(g.ctx(), "app.example.com"); err == nil || !strings.Contains(err.Error(), targetNotApproved) {
		t.Fatalf("unapproved name: %v", err)
	}
	g.pin("app.example.com", 443, "203.0.113.7")
	if err := LookupAllowed(g.ctx(), "app.example.com"); err != nil {
		t.Fatalf("pin on any port should approve the lookup: %v", err)
	}
	g.store.exempt = []db.TargetExemption{{Host: "other.example.com", Port: 443}}
	if err := LookupAllowed(g.ctx(), "other.example.com"); err != nil {
		t.Fatalf("stored exemption on any port should approve the lookup: %v", err)
	}
	if err := LookupAllowed(g.ctx(), "sub.other.example.com"); err == nil {
		t.Fatal("an exemption must not approve a different name")
	}
}
