// SPDX-License-Identifier: AGPL-3.0-only

package alerts

import (
	"context"
	"encoding/json"

	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/changesummary"
	"github.com/dockwell/dockwell/internal/store"
)

// FailureSummary reads the message for a failed change's already visible title.
// Earlier alerts and unusable message data still have their original words.
func FailureSummary(ctx context.Context, tx *store.Tx, changeID, summary string) *v1.ChangeSummary {
	if changeID == "" || summary == "" {
		return nil
	}
	raw, err := tx.ChangeSummaryJSON(ctx, changeID)
	if err != nil || len(raw) == 0 {
		return nil
	}
	var message v1.ChangeSummary
	if json.Unmarshal(raw, &message) != nil || changesummary.English(&message) != summary {
		return nil
	}
	return &message
}
