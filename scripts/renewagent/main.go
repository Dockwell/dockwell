// SPDX-License-Identifier: AGPL-3.0-only

// Command renewagent renews a server's certificate with the control plane its
// identity names, as the agent does two thirds into the certificate's life, and
// keeps it, for scripts/control-move.sh, which needs a renewal on the new control
// server before an undo. Stop the agent first. It is never part of a release.
//
//	go run ./scripts/renewagent <agent folder>
package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/dockwell/dockwell/internal/agent/enroll"
	"github.com/dockwell/dockwell/internal/pki"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: renewagent <agent folder>")
		os.Exit(2)
	}
	if err := renew(os.Args[1]); err != nil {
		fmt.Fprintln(os.Stderr, "renewagent:", err)
		os.Exit(1)
	}
}

func renew(dir string) error {
	id, err := enroll.Load(dir)
	if err != nil {
		return err
	}
	before := pki.SerialString(id.Cert())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := id.Renew(ctx); err != nil {
		return err
	}
	if err := id.Save(dir); err != nil {
		return err
	}
	fmt.Printf("%s %s\n", before, pki.SerialString(id.Cert()))
	return nil
}
