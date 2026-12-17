// SPDX-License-Identifier: AGPL-3.0-only

//go:build !linux

package agent

import (
	"context"
	"time"
)

type drainWatch struct{}

func (*drainWatch) add(context.Context, string)   {}
func (*drainWatch) wait(ctx context.Context) bool { return sleep(ctx, time.Second) }

func (*drainWatch) join() {}
