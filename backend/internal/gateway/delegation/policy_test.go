package delegation

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// fake 只模拟单进程事务。并发用例共享同一份内存记录。
type fake struct {
	target Scope
	sync.Mutex
	g        Grant
	now      time.Time
	entries  []Attempt
	consumed map[int]bool
	change   func(*Dispatch, *Order)
	calls    int
	fail     bool
}

func fixture() (*fake, Order) {
	s := Scope{
		Batch:     "example-batch",
		Project:   "example-project",
		Principal: "example-client",
		Provider:  "example-provider",
		Model:     "example-model",
		Account:   101,
	}
	start := time.Unix(1000, 0)
	g := Grant{
		Scope:         s,
		Decision:      "fixture",
		Revision:      "v1",
		Approved:      true,
		OwnerVerified: true,
		Starts:        start,
		Expires:       start.Add(time.Minute),
	}
	m := &fake{target: s, g: g, now: start, consumed: map[int]bool{}}
	return m, Order{Scope: s, Original: "original", Logical: "logical", Digest: "body-id", Verified: true}
}

func (m *fake) ClaimOnce(_ context.Context, o Order, decide func(Claim) (Attempt, error)) (Attempt, error) {
	m.Lock()
	defer m.Unlock()
	c := Claim{Grant: m.g, Now: m.now, Used: len(m.entries)}
	for _, a := range m.entries {
		c.SeenOriginal = c.SeenOriginal || a.Original == o.Original
		c.SeenLogical = c.SeenLogical || a.Logical == o.Logical
	}
	a, e := decide(c)
	if e == nil {
		m.entries = append(m.entries, a)
	}
	return a, e
}

func (m *fake) ConsumeOnce(_ context.Context, a Attempt, check func(Order, Dispatch) error, send func() error) error {
	m.Lock()
	defer m.Unlock()
	o := a.Order
	d := Dispatch{
		Live: m.g, Now: m.now, Recorded: m.entries[a.Slot-1], Fresh: !m.consumed[a.Slot],
		Committed: true, AuditReady: true, Pinned: true, SingleAttempt: true,
	}
	if m.change != nil {
		m.change(&d, &o)
	}
	if err := check(o, d); err != nil {
		return err
	}
	m.consumed[a.Slot] = true
	return send()
}

var errTimeout = errors.New("simulated timeout")

func (m *fake) try(o Order) error {
	return m.target.Evaluate(context.Background(), m, o, func() error {
		m.calls++
		if m.fail {
			return errTimeout
		}
		return nil
	})
}

func TestNoAuthority(t *testing.T) {
	m, o := fixture()
	if m.target.Evaluate(context.Background(), nil, o, func() error {
		t.Fatal("unexpected send")
		return nil
	}) == nil {
		t.Fatal("unexpected decision or attempt count")
	}
	for i, f := range []func(*Grant){
		func(g *Grant) { *g = Grant{} },
		func(g *Grant) { g.Approved = false },
		func(g *Grant) { g.OwnerVerified = false },
		func(g *Grant) { g.Decision = "" },
		func(g *Grant) { g.Revision = "" },
		func(g *Grant) { g.Revoked = true },
		func(g *Grant) { g.Starts = m.now.Add(time.Second) },
		func(g *Grant) { g.Expires = m.now },
	} {
		x, _ := fixture()
		f(&x.g)
		if x.try(o) == nil || x.calls != 0 || len(x.entries) != 0 {
			t.Fatalf("case %d: expected denial without a send", i)
		}
	}
}

func TestWrongTarget(t *testing.T) {
	for i, f := range []func(*Order){
		func(o *Order) { o.Account++ },
		func(o *Order) { o.Model = "alias/" + o.Model },
		func(o *Order) { o.Provider = "other" },
		func(o *Order) { o.Project = "other" },
		func(o *Order) { o.Principal = "other" },
		func(o *Order) { o.Batch = "other" },
		func(o *Order) { o.Original = "" },
		func(o *Order) { o.Logical = "" },
		func(o *Order) { o.Verified = false },
		func(o *Order) { o.Digest = "" },
	} {
		m, o := fixture()
		f(&o)
		if m.try(o) == nil || m.calls != 0 {
			t.Fatalf("case %d: expected denial without a send", i)
		}
	}
}

func TestFence(t *testing.T) {
	for i, f := range []func(*Dispatch, *Order){
		func(d *Dispatch, o *Order) { d.Live.Revoked = true },
		func(d *Dispatch, o *Order) { d.Now = d.Live.Expires },
		func(d *Dispatch, o *Order) { d.Live.Revision = "v2" },
		func(d *Dispatch, o *Order) { d.Live.Decision = "renewed" },
		func(d *Dispatch, o *Order) { o.Digest = "changed" },
		func(d *Dispatch, o *Order) { d.Fresh = false },
		func(d *Dispatch, o *Order) { d.Committed = false },
		func(d *Dispatch, o *Order) { d.AuditReady = false },
		func(d *Dispatch, o *Order) { d.SingleAttempt = false },
		func(d *Dispatch, o *Order) { d.Pinned = false },
		func(d *Dispatch, o *Order) { d.Recorded.Slot++ },
	} {
		m, o := fixture()
		m.change = f
		if m.try(o) == nil || m.calls != 0 || len(m.entries) != 1 {
			t.Fatalf("case %d: expected denial without a send", i)
		}
	}
}

func TestNoReplay(t *testing.T) {
	m, o := fixture()
	if m.try(o) != nil {
		t.Fatal("unexpected decision or attempt count")
	}
	alt := o
	alt.Logical = "replacement"
	x := o
	x.Original = "different"
	y := o
	y.Digest = "changed"
	for i, v := range []Order{o, alt, x, y} {
		if m.try(v) == nil {
			t.Fatalf("case %d: expected denial without a send", i)
		}
	}
	if m.calls != 1 || len(m.entries) != 1 {
		t.Fatal("unexpected decision or attempt count")
	}
}

func TestFailuresExhaustBatch(t *testing.T) {
	m, o := fixture()
	m.fail = true
	for i := range 4 {
		o.Logical = fmt.Sprint(i)
		o.Original = o.Logical
		want := errTimeout
		if i == 3 {
			want = ErrDenied
		}
		if err := m.try(o); !errors.Is(err, want) {
			t.Fatalf("attempt %d: got %v, want %v", i+1, err, want)
		}
	}
	m.g.Revision = "v2"
	m.fail = false
	if m.try(o) == nil || m.calls != 3 || len(m.entries) != 3 {
		t.Fatal("unexpected decision or attempt count")
	}
}

func TestContention(t *testing.T) {
	for _, same := range []bool{true, false} {
		m, o := fixture()
		var wg sync.WaitGroup
		for i := range 32 {
			v := o
			if !same {
				v.Logical = fmt.Sprint(i)
				v.Original = v.Logical
			}
			wg.Go(func() {
				_ = m.try(v)
			})
		}
		wg.Wait()
		expected := 3
		if same {
			expected = 1
		}
		if m.calls != expected || len(m.entries) != expected {
			t.Fatal(m.calls)
		}
	}
}

func TestPinnedScope(t *testing.T) {
	m, o := fixture()
	o.Account++
	m.g.Scope = o.Scope
	if !errors.Is(m.try(o), ErrDenied) || m.calls != 0 || len(m.entries) != 0 {
		t.Fatal("request and grant cannot replace configured target")
	}
}

func TestCancelledBeforeSend(t *testing.T) {
	m, o := fixture()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.change = func(*Dispatch, *Order) { cancel() }
	err := m.target.Evaluate(ctx, m, o, func() error {
		m.calls++
		return nil
	})
	if !errors.Is(err, ErrDenied) || m.calls != 0 || len(m.entries) != 1 {
		t.Fatal(err, m.calls, len(m.entries))
	}
}
