// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"io"
	"strings"
	"testing"
)

func TestFleetCacheLoginUsesRESPAndKeepsPasswordOutOfErrors(t *testing.T) {
	password := "pass\r\npassword"
	for _, response := range []string{"+OK\r\n", "-WRONGPASS " + password} {
		var sent bytes.Buffer
		conn := struct {
			io.Reader
			io.Writer
		}{strings.NewReader(response), &sent}
		err := cacheLogin(conn, "reader", password)
		if response == "+OK\r\n" && err != nil ||
			response != "+OK\r\n" && (err == nil || strings.Contains(err.Error(), password)) {
			t.Fatalf("cache check error = %v", err)
		}
		if want := "*3\r\n$4\r\nAUTH\r\n$6\r\nreader\r\n$14\r\n" + password + "\r\n"; sent.String() != want {
			t.Errorf("cache check sent %q, want %q", &sent, want)
		}
	}
}
