// SPDX-License-Identifier: AGPL-3.0-only

package connection

import (
	"testing"

	"google.golang.org/protobuf/proto"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
)

func TestDrainRetarget(t *testing.T) {
	typ := Type{}
	for _, c := range []*r.ConnectionSpec{
		{Kind: r.LinkKind_LINK_KIND_LOKI, Loki: &r.ConnectionLoki{Url: "https://logs.example.com/push", Password: "secret-ingest"}},
		{Kind: r.LinkKind_LINK_KIND_OTLP, Otlp: &r.ConnectionOtlp{Url: "https://logs.example.com/v1/logs", Headers: []*r.DrainHeader{{Name: "Authorization", Value: "Bearer secret-ingest"}}}},
	} {
		if err := typ.Validate(c); err != nil {
			t.Fatal(err)
		}
		if !DrainHeldByApp(c, []string{"secret-ingest"}) {
			t.Fatal("shared secret missed")
		}
		moved := proto.CloneOf(c)
		if moved.Loki != nil {
			moved.Loki.Url += "/other"
			moved.Loki.Password = ""
		} else {
			moved.Otlp.Url += "/other"
			moved.Otlp.Headers[0].Value = ""
		}
		if _, err := typ.Keep(c, moved); err == nil {
			t.Fatal("kept a key on retarget")
		}
		c.Shared = true
		if typ.Validate(c) == nil {
			t.Fatal("shared connection")
		}
	}
}

func TestDrainAnonymousRetarget(t *testing.T) {
	c := &r.ConnectionSpec{Kind: r.LinkKind_LINK_KIND_LOKI, Loki: &r.ConnectionLoki{Url: "https://logs.example.com/first"}}
	moved := proto.CloneOf(c)
	moved.Loki.Url = "https://logs.example.com/second"
	if kept, err := (Type{}).Keep(c, moved); err != nil || kept.Reason != "" {
		t.Fatal(kept, err)
	}
}
