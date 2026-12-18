// SPDX-License-Identifier: AGPL-3.0-only

package system

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/hosttool"
)

// What a drain reads of the system log (ADR 0141 slice 4a): the journal through
// journalctl from a position, or /var/log/messages where there's no journal.

// ErrNoJournal is a server that keeps no journal.
var ErrNoJournal = errors.New("this server keeps no journal")

// drainFields are all a drain reads of an entry. journalctl adds the cursor, the
// time and the boot ID itself.
const drainFields = "MESSAGE,PRIORITY,_SYSTEMD_UNIT,SYSLOG_IDENTIFIER"

// HasJournal reports a server whose system log is the journal.
func (r *Reader) HasJournal() bool {
	return r != nil && r.Unavailable == "" && r.exists("run/systemd/journal")
}

// MessagesFile is /var/log/messages, below the stand's root in a test, or ""
// where there's none.
func (r *Reader) MessagesFile() string {
	if r == nil || r.Unavailable != "" || !r.exists(filepath.Join("var", "log", "messages")) {
		return ""
	}
	root := r.Root
	if root == "" {
		root = "/"
	}
	return filepath.Join(root, "var", "log", "messages")
}

// OwnUnit is the unit Dockwell runs in, dockwell.service unless an install named
// it otherwise.
func (r *Reader) OwnUnit() string {
	if u := r.ownUnit(); u != "" {
		return u
	}
	return "dockwell.service"
}

// DrainJournal reads the journal oldest first for a drain: of unit, or the whole
// system log when it's empty, from cursor, inclusive, or since a time when it's
// empty. Each line is read into buf, which bounds it: a longer one comes as nil.
// It stops when each says so.
func (r *Reader) DrainJournal(ctx context.Context, unit, cursor string, since time.Time, buf []byte, each func(line []byte) bool) error {
	if !r.HasJournal() {
		return ErrNoJournal
	}
	if strings.ContainsAny(cursor, "\n\x00 ") || unit != "" && !unitName().MatchString(unit) {
		return errors.New("that isn't a place in this server's journal")
	}
	// --all prints a field past 4,096 bytes, which is otherwise null; the
	// line's bound still holds (MaxJournalLine).
	args := []string{"-o", "json", "--all", "--no-pager", "--output-fields=" + drainFields}
	if unit != "" {
		args = append(args, "--unit="+unit)
	} else {
		args = append(args, "--system")
	}
	if cursor != "" {
		args = append(args, "--cursor="+cursor)
	} else {
		args = append(args, "--since=@"+strconv.FormatInt(since.Unix(), 10))
	}
	read := 0
	counted := func(line []byte) bool {
		read++
		return each(line)
	}
	_, res, err := r.Tools.StreamInto(ctx, journalctl, args, buf, counted)
	if err == nil && res.Code > 0 && read == 0 && strings.Contains(res.Errs, "output-fields") {
		// systemd before 236 has no --output-fields: the fields are read and passed over.
		_, res, err = r.Tools.StreamInto(ctx, journalctl, dropArg(args, "--output-fields="+drainFields), buf, counted)
	}
	if err != nil {
		return fmt.Errorf("can't read the server's journal: %w", err)
	}
	if res.Code > 0 && read == 0 {
		return fmt.Errorf("can't read the server's journal: %w", hosttool.Fail("journalctl", res))
	}
	return nil
}

// MessagesEntry reads a line of a syslog file, as the system log shows one.
func MessagesEntry(text string, year int) (*dockwellv1.SystemLogLine, bool) {
	return messagesEntry(text, year)
}
