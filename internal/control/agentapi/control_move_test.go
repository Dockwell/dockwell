// SPDX-License-Identifier: AGPL-3.0-only

package agentapi_test

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/control/agentapi"
)

// sendBack is a control plane that moved, or was taken back: it sends every
// agent to where it went, or refuses it.
type sendBack struct {
	moved  *agentv1.ControlMoved
	refuse error
}

func (sendBack) Current() *agentv1.Generation { return &agentv1.Generation{Number: 1, Id: "gen_1"} }

func (s sendBack) Admit(context.Context, string, *agentv1.Generation, bool) (*agentv1.ControlMoved, error) {
	return s.moved, s.refuse
}

// An agent that connects once the control plane moved is welcomed and told where
// it went before anything is written for it, as the store is fenced by then; one
// it refuses gets why (ADR 0126, M5).
func TestAnAgentIsSentOnBeforeAnythingIsWrittenForIt(t *testing.T) {
	t.Parallel()
	moved := &agentv1.ControlMoved{ControlUrl: "https://203.0.113.9:7443", Generation: &agentv1.Generation{Number: 2, Id: "gen_2", Mac: []byte("m")}}
	s := startStackWith(t, 5*time.Second, slog.New(slog.DiscardHandler), true, agentapi.WithGenerations(sendBack{moved: moved}))
	id := s.enrollLocal(t)
	s.db.Fence("tests: the control plane moved")
	client, release, err := id.Client()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	stream := client.Connect(t.Context())
	defer func() { _ = stream.CloseRequest(); _ = stream.CloseResponse() }()
	if err := stream.Send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_Hello{Hello: &agentv1.Hello{FollowsControlMoves: true, WritesReferences: true}}}); err != nil {
		t.Fatal(err)
	}
	welcome, err := stream.Receive()
	if err != nil || welcome.GetWelcome().GetGeneration().GetId() != "gen_1" {
		t.Fatalf("the hello was answered with %v, %v; want a welcome", welcome, err)
	}
	told, err := stream.Receive()
	if err != nil || !proto.Equal(told.GetControlMoved(), moved) {
		t.Fatalf("after the welcome came %v, %v; want where the control plane went", told, err)
	}
	if _, err := stream.Receive(); err != nil && connect.CodeOf(err) != connect.CodeUnknown && !strings.Contains(err.Error(), "EOF") {
		t.Fatalf("the stream after ControlMoved = %v, want it to end", err)
	}

	refused := startStackWith(t, 5*time.Second, slog.New(slog.DiscardHandler), true, agentapi.WithGenerations(sendBack{refuse: errors.New("a newer control plane leads this server")}))
	other := refused.enrollLocal(t)
	c2, release2, err := other.Client()
	if err != nil {
		t.Fatal(err)
	}
	defer release2()
	s2 := c2.Connect(t.Context())
	defer func() { _ = s2.CloseRequest(); _ = s2.CloseResponse() }()
	if err := s2.Send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_Hello{Hello: &agentv1.Hello{}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.Receive(); connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "newer control plane") {
		t.Fatalf("a refused agent = %v, want failed precondition with why", err)
	}
}
