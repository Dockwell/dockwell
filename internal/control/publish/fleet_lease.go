// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/dnswork"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/store"
)

type receiptCommit func(context.Context, func(*store.Tx) error) error

// The receipt used to select a lease can be stale by the time we acquire it.
// Compare it again before contacting the provider. Aliases of a connection
// share the provider kind and pinned zone, and so also share the lease.
func (p *Publisher) withFleetRecord(ctx context.Context, row *store.CloudflareRecord, emergency bool, write func(context.Context, receiptCommit) error) error {
	run := func(ctx context.Context, commit receiptCommit) error {
		if err := commit(ctx, func(tx *store.Tx) error {
			current, err := tx.CloudflareRecordByID(ctx, row.ID)
			if err != nil {
				return err
			}
			if current.RouteID != row.RouteID || current.ChangeID != row.ChangeID || current.Provider != row.Provider ||
				current.ZoneID != row.ZoneID || current.State != row.State || current.WithdrawalActionID != row.WithdrawalActionID || !ownsLive(receiptRecord(*row), receiptRecord(current)) {
				return dnsproviders.ErrOwnershipChanged
			}
			// A newer unanswered attempt can have the same state and no ID.
			// Reconcile against its current deadline, never a stale one.
			*row = current
			return nil
		}); err != nil {
			return err
		}
		if !emergency && row.State == store.CloudflareWithdrawing && recordKindOf(*row) == dnsprovider.Hetzner {
			if err := p.settleWithdrawal(ctx, row, commit); err != nil {
				return err
			}
			if !row.Fleet && row.State == store.CloudflareWithdrawn {
				// Settlement already retired this deleted route's receipt.
				return nil
			}
		}
		return write(ctx, commit)
	}
	set := dnsproviders.RRSet{Name: strings.ToLower(row.Name), Type: row.Type}
	leased := func(ctx context.Context, lease *dnsproviders.Leases) error { return run(ctx, lease.Commit) }
	if emergency {
		return dnsproviders.WithEmergencyWithdrawalLease(ctx, p.DB, recordKindOf(*row), row.ZoneID, set, leased)
	}
	return dnsproviders.WithLeases(ctx, p.DB, recordKindOf(*row), row.ZoneID, []dnsproviders.RRSet{set}, leased)
}

// CheckDNSRemoval fences the revision before the route disappears. Each
// provider step still leases and checks its receipt at the point of deletion.
func (p *Publisher) CheckDNSRemoval(ctx context.Context, tx *store.Tx, routeID string) error {
	rows, err := tx.CloudflareRecordsOf(ctx, routeID)
	if err != nil {
		return err
	}
	for i := range rows {
		if dnsprovider.IsGuarded(rows[i].ProviderKind) {
			continue
		}
		if err := p.fenceHandover(ctx, tx, rows[i]); err != nil {
			return err
		}
	}
	return nil
}

// updateHandover retries the entire store-only transaction so the current
// holder can commit and we read the receipts it actually left behind.
func (p *Publisher) updateHandover(ctx context.Context, fn func(context.Context, *store.Tx) error) error {
	return store.WaitForDNSLease(ctx, func(wait context.Context) error {
		return p.DB.Update(wait, func(tx *store.Tx) error { return fn(wait, tx) })
	})
}

// Try the same RRSet lease inside the handover transaction. Waiting on an
// active writer here would hold the transaction that writer needs to finish.
// Removing our generation inside this transaction keeps the key locked until
// commit, when the next holder must re-read the released receipt.
func (p *Publisher) fenceHandover(ctx context.Context, tx *store.Tx, row store.CloudflareRecord) error {
	if row.Type == store.CloudflarePendingType {
		return nil
	}
	if err := p.withdrawalPending(row); err != nil {
		return err
	}
	l := store.DNSLease{Provider: recordKindOf(row), ZoneID: row.ZoneID, Name: strings.ToLower(row.Name), Type: row.Type, Holder: rand.Text()}
	if err := tx.TakeDNSLease(ctx, &l); err != nil {
		return err
	}
	return tx.FenceDNSLease(ctx, l, true)
}

// withdrawalPending is the only gate for a pending receipt. One deadline
// bounds the whole attempt, including action polling and provider failures.
func (p *Publisher) withdrawalPending(row store.CloudflareRecord) error {
	if row.State != store.CloudflareWithdrawing || recordKindOf(row) != dnsprovider.Hetzner {
		return nil
	}
	var end time.Time
	if row.AttemptUntil != nil {
		end = *row.AttemptUntil
	} else if row.CheckedAt != nil {
		// Older receipts did not retain the deadline alongside the action.
		end = row.CheckedAt.Add(withdrawalWindow)
	}
	if !p.now().Before(end) {
		return nil
	}
	return fmt.Errorf("%s: %w. Sync the zone and try again shortly", row.Name, dnswork.ErrRemovalPending)
}

// Resolve the live state before a store-only handover. The transaction
// checks the lease again in case a new removal has started since the read.
func (p *Publisher) handoverReceipt(ctx context.Context, id string) (store.CloudflareRecord, error) {
	var row store.CloudflareRecord
	err := p.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		row, err = tx.CloudflareRecordByID(ctx, id)
		return err
	})
	if err == nil && row.State == store.CloudflareWithdrawing && recordKindOf(row) == dnsprovider.Hetzner {
		err = p.reconcileWithdrawal(ctx, &row)
		if err == nil && !row.Fleet && row.State == store.CloudflareWithdrawn {
			err = store.ErrNotFound
		}
	}
	return row, err
}

// Reconcile pending removals before trying to release the whole route.
func (p *Publisher) settleWithdrawals(ctx context.Context, routeID string) error {
	var rows []store.CloudflareRecord
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		rows, err = tx.CloudflareRecordsOf(ctx, routeID)
		return err
	}); err != nil {
		return err
	}
	for i := range rows {
		row := &rows[i]
		if row.State != store.CloudflareWithdrawing || recordKindOf(*row) != dnsprovider.Hetzner {
			continue
		}
		if err := p.reconcileWithdrawal(ctx, row); err != nil {
			return err
		}
	}
	return nil
}

func (p *Publisher) reconcileWithdrawal(ctx context.Context, row *store.CloudflareRecord) error {
	return p.withFleetRecord(ctx, row, false, func(context.Context, receiptCommit) error { return nil })
}

const withdrawalWindow = 2 * time.Minute

// A missing action and an expired attempt both require a fresh value read.
// Never infer absence from a failed request or from a different zone.
func (p *Publisher) withdrawalState(ctx context.Context, row store.CloudflareRecord) (string, error) {
	// Only a still-pending attempt can leave the receipt unchanged. Once
	// it expires, normal drift can retry an unavailable provider or zone.
	unavailable := func(err error) (string, error) {
		if pending := p.withdrawalPending(row); pending != nil {
			return "", errors.Join(pending, err)
		}
		return store.CloudflareUnreadable, err
	}
	t, err := p.target(ctx, row.Provider, row.Name)
	if err != nil {
		return unavailable(err)
	}
	if !sameRecordScope(row, t) {
		return unavailable(fmt.Errorf("%s is no longer in its original zone at %s", row.Name, t.displayName))
	}
	missing := false
	if row.WithdrawalActionID != 0 && p.withdrawalPending(row) != nil {
		hz, ok := t.dns.(interface {
			RemovalStatus(context.Context, int64) (string, error)
		})
		if !ok {
			return unavailable(errors.New("can't check the Hetzner removal action"))
		}
		status, pollErr := hz.RemovalStatus(ctx, row.WithdrawalActionID)
		var api *dnsproviders.APIError
		missing = errors.As(pollErr, &api) && (api.Status == http.StatusNotFound || api.ErrorCode == "not_found")
		if pending := p.withdrawalPending(row); !missing && pending != nil {
			if pollErr != nil {
				return "", errors.Join(pending, pollErr)
			}
			switch status {
			case "success":
				return store.CloudflareWithdrawn, nil
			case "error":
				return store.CloudflarePublished, nil
			default:
				return "", pending
			}
		}
	}
	records, err := t.dns.RecordsAt(ctx, t.zone, row.Name)
	if err != nil {
		// A 404 retired the handle even when the value read fails.
		if missing {
			return store.CloudflareUnreadable, err
		}
		return unavailable(err)
	}
	for _, x := range records {
		if x.Type != row.Type || !sameCanonicalValue(row.Type, x.Content, row.Content) {
			continue
		}
		if pending := p.withdrawalPending(row); !missing && pending != nil {
			return "", pending
		}
		if !ownsLive(receiptRecord(row), x) {
			return store.CloudflareChanged, nil
		}
		return store.CloudflarePublished, nil
	}
	return store.CloudflareWithdrawn, nil
}

func (p *Publisher) settleWithdrawal(ctx context.Context, row *store.CloudflareRecord, commit receiptCommit) error {
	state, readErr := p.withdrawalState(ctx, *row)
	if state == "" {
		return readErr
	}
	forget := !row.Fleet && state == store.CloudflareWithdrawn
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := commit(saveCtx, func(tx *store.Tx) error {
		if forget {
			if err := p.keepBackup(saveCtx, tx, row.ID); err != nil {
				return err
			}
			return tx.DeleteCloudflareRecord(saveCtx, row.ID)
		}
		return tx.SetWithdrawal(saveCtx, row.ID, state, 0, nil, p.now())
	}); err != nil {
		return err
	}
	if !forget && state == store.CloudflareWithdrawn {
		p.note(ctx, ActionWithdrawn, row.RouteID, told{Provider: row.Provider, ProviderKind: recordKindOf(*row), Target: row.Zone, Name: row.Name, Action: int(resource.ProviderDeleteRecord)})
	}
	row.State, row.WithdrawalActionID, row.AttemptUntil = state, 0, nil
	return readErr
}

// removeWithReceipt records uncertainty before a Hetzner POST, persists an
// acknowledged action before polling, and rolls back definite failures even
// when the request context was cancelled. The generation still fences writes.
func (p *Publisher) removeWithReceipt(ctx context.Context, t *target, row store.CloudflareRecord, policy deletePolicy, commit receiptCommit) error {
	if t.providerKind != dnsprovider.Hetzner {
		return t.deleteOwned(ctx, receiptRecord(row), policy, nil)
	}
	save := func(state string, actionID int64, until *time.Time) error {
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		return commit(saveCtx, func(tx *store.Tx) error {
			return tx.SetWithdrawal(saveCtx, row.ID, state, actionID, until, p.now())
		})
	}
	until := p.now().Add(withdrawalWindow)
	if err := save(store.CloudflareWithdrawing, 0, &until); err != nil {
		return err
	}
	err := t.deleteOwned(ctx, receiptRecord(row), policy, func(id int64) error {
		return save(store.CloudflareWithdrawing, id, &until)
	})
	if err != nil && !errors.Is(err, dnswork.ErrRemovalPending) {
		return errors.Join(err, save(row.State, row.WithdrawalActionID, row.AttemptUntil))
	}
	return err
}
