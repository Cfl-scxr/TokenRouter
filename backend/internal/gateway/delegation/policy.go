// Package delegation 定义单一目标的限次委派规则。它不创建授权，也不负责网络传输。
package delegation

import (
	"context"
	"errors"
	"time"
)

var ErrDenied = errors.New("delegated attempt denied")

// Scope 来自服务端配置。批次在更换授权版本后仍沿用原来的计数。
type Scope struct {
	Batch, Project, Principal, Provider, Model string
	Account                                    int64
}

// Grant 由可信授权服务提供。有效期包含开始时刻，不包含截止时刻。
type Grant struct {
	Scope
	Decision, Revision               string
	Approved, OwnerVerified, Revoked bool
	Starts, Expires                  time.Time
}

// Order 由服务端核验原业务单、逻辑请求和请求摘要后构造。
type Order struct {
	Scope
	Original, Logical, Digest string
	Verified                  bool
}

type Attempt struct {
	Order
	Decision, Revision string
	Slot               int
}

const maxAttempts = 3

func (s Scope) permits(g Grant, o Order, now time.Time) bool {
	return s.Batch != "" && s.Project != "" && s.Principal != "" &&
		s.Account > 0 && s.Provider != "" && s.Model != "" &&
		g.Scope == s && o.Scope == s &&
		g.Approved && g.OwnerVerified && !g.Revoked &&
		g.Decision != "" && g.Revision != "" &&
		o.Verified && o.Original != "" && o.Logical != "" && o.Digest != "" &&
		!now.IsZero() && !g.Starts.IsZero() && !g.Expires.IsZero() &&
		!now.Before(g.Starts) && now.Before(g.Expires)
}

// Claim 在同一批次的事务里读取。两种请求标识都必须唯一。
type Claim struct {
	Grant                     Grant
	Now                       time.Time
	Used                      int
	SeenOriginal, SeenLogical bool
}

func (s Scope) reserve(o Order, c Claim) (Attempt, error) {
	if !s.permits(c.Grant, o, c.Now) || c.Used < 0 || c.Used >= maxAttempts || c.SeenOriginal || c.SeenLogical {
		return Attempt{}, ErrDenied
	}
	return Attempt{Order: o, Decision: c.Grant.Decision, Revision: c.Grant.Revision, Slot: c.Used + 1}, nil
}

// Dispatch 对应实际发送前的授权和已提交的占用记录。
type Dispatch struct {
	Live                                                Grant
	Now                                                 time.Time
	Recorded                                            Attempt
	Fresh, Committed, AuditReady, Pinned, SingleAttempt bool
}

func (s Scope) check(a Attempt, current Order, d Dispatch) error {
	if !s.permits(d.Live, current, d.Now) || d.Recorded != a || a.Order != current ||
		a.Slot < 1 || a.Slot > maxAttempts || a.Decision != d.Live.Decision || a.Revision != d.Live.Revision ||
		!d.Fresh || !d.Committed || !d.AuditReady || !d.Pinned || !d.SingleAttempt {
		return ErrDenied
	}
	return nil
}

// Ledger 的实现负责跨进程互斥、持久化和审计。回调必须同步、串行执行，不得保存。
type Ledger interface {
	// ClaimOnce 在批次事务内调用判定函数，持久化占用后返回。失败或超时不退还次数。
	ClaimOnce(context.Context, Order, func(Claim) (Attempt, error)) (Attempt, error)
	// ConsumeOnce 必须将撤销与开始发送串行化。复核通过后持久化消费，
	// 在同一临界区确认仍有效并调用一次发送。结果未知时只查询原记录。
	ConsumeOnce(context.Context, Attempt, func(Order, Dispatch) error, func() error) error
}

// Evaluate 先占用额度，再核对同一份授权及请求。调用方必须禁止重试和备用路由。
func (s Scope) Evaluate(ctx context.Context, ledger Ledger, order Order, send func() error) error {
	if ledger == nil || send == nil || ctx.Err() != nil || s != order.Scope {
		return ErrDenied
	}
	var claimed Attempt
	a, err := ledger.ClaimOnce(ctx, order, func(c Claim) (Attempt, error) {
		var e error
		claimed, e = s.reserve(order, c)
		return claimed, e
	})
	if err != nil {
		return err
	}
	if a != claimed || a.Slot == 0 || ctx.Err() != nil {
		return ErrDenied
	}
	checked, used := false, false
	var result error
	err = ledger.ConsumeOnce(ctx, a, func(o Order, d Dispatch) error {
		if checked || used || ctx.Err() != nil || s.check(a, o, d) != nil {
			checked = false
			return ErrDenied
		}
		checked = true
		return nil
	}, func() error {
		if !checked || used || ctx.Err() != nil {
			return ErrDenied
		}
		used = true
		result = send()
		return result
	})
	if err != nil {
		return err
	}
	if !used {
		return ErrDenied
	}
	return result
}
