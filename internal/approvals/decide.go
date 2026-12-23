// Package approvals decides single-step approvals against stored chains
// (platform-go chainstore). The service has no in-flight approval record: the
// approval is one call, so the decision is made against the chain active at
// that moment and nothing needs pinning to a version.
package approvals

import (
	"context"
	"errors"
	"fmt"

	"github.com/alvor-technologies/iag-platform-go/approvalchain"
	"github.com/alvor-technologies/iag-platform-go/approvalchain/chainstore"
)

// Decision says which desk the caller cleared.
type Decision struct {
	// ChainKey is the version the decision was made on ("commission@2").
	ChainKey  string
	Desk      approvalchain.DeskKey
	DeskLabel string
	// Override is set when an administrator cleared a desk they do not hold.
	Override bool
}

// Decide checks that actor may make the approval described by opt.
//
// The chain may have several desks (an administrator can add them), but the
// service decides in one call, so the caller must hold the last desk that
// engages for this request: the most senior one, as chains run junior to
// senior. When no desk engages (every desk is banded above the request) the
// caller must hold any desk of the chain, so an approval is never open to
// someone no desk names.
//
// requester is who asked for the approval (blank when nobody did); a desk
// refuses its own requester unless it has AllowRequester.
//
// Errors are approvalchain's: ErrForbidden, ErrMissingPermission and
// ErrSelfApproval mean 403; ErrUnknownChain is a configuration fault.
func Decide(ctx context.Context, st *chainstore.Store, chainKey string, actor approvalchain.Actor, opt approvalchain.Options, requester string) (Decision, error) {
	eng, err := st.Engine(ctx)
	if err != nil {
		return Decision{}, fmt.Errorf("approval chains: %w", err)
	}
	pinned, err := st.Pin(ctx, chainKey)
	if err != nil {
		return Decision{}, approvalchain.ErrUnknownChain
	}
	chain, ok := eng.Registry().Get(pinned)
	if !ok {
		return Decision{}, approvalchain.ErrUnknownChain
	}
	type attempt struct {
		opt  approvalchain.Options
		desk approvalchain.Desk
	}
	var attempts []attempt
	if engaged := chain.Engaged(opt); len(engaged) > 0 {
		attempts = append(attempts, attempt{opt, engaged[len(engaged)-1]})
	} else {
		for _, d := range chain.Desks {
			attempts = append(attempts, attempt{onlyDesk(chain, d, opt), d})
		}
	}
	var last error = approvalchain.ErrForbidden
	for _, at := range attempts {
		engaged := chain.Engaged(at.opt)
		idx := -1
		for i, d := range engaged {
			if d.Key == at.desk.Key {
				idx = i
			}
		}
		if idx < 0 {
			continue
		}
		state := approvalchain.State{
			ChainKey: pinned, Status: approvalchain.StatusInFlight,
			Desk: at.desk.Key, StageIndex: idx,
			Amount: at.opt.Amount, Scope: at.opt.Scope, Measures: at.opt.Measures,
			Requester: requester,
			Skip:      at.opt.Skip,
		}
		// The engine walks one step from the cursor; the cursor sits on the
		// desk being cleared, so an approval here completes the request only
		// when it is the last engaged desk, which it is by construction.
		out, err := eng.Advance(state, actor, "")
		if err != nil {
			last = err
			continue
		}
		step := out.History[len(out.History)-1]
		return Decision{ChainKey: pinned, Desk: at.desk.Key, DeskLabel: at.desk.Label, Override: step.Override}, nil
	}
	return Decision{}, last
}

// IsDenied reports whether err is the caller not being allowed to approve.
func IsDenied(err error) bool {
	return errors.Is(err, approvalchain.ErrForbidden) ||
		errors.Is(err, approvalchain.ErrMissingPermission) ||
		errors.Is(err, approvalchain.ErrSelfApproval)
}

// onlyDesk is opt reshaped so that exactly one desk engages: the others are
// skipped and the request meets the desk's own minimum.
func onlyDesk(c *approvalchain.Chain, d approvalchain.Desk, opt approvalchain.Options) approvalchain.Options {
	out := approvalchain.Options{Amount: opt.Amount, Scope: opt.Scope, Measures: map[string]float64{}}
	for k, v := range opt.Measures {
		out.Measures[k] = v
	}
	if d.Measure == "" || d.Measure == approvalchain.MeasureAmount {
		out.Amount = d.MinAmount
	} else {
		out.Measures[d.Measure] = d.MinAmount
	}
	for _, o := range c.Desks {
		if o.Key != d.Key {
			out.Skip = append(out.Skip, o.Key)
		}
	}
	return out
}
