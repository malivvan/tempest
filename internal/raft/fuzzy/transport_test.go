// Copyright IBM Corp. 2013, 2025
// SPDX-License-Identifier: MPL-2.0

package fuzzy

import (
	"testing"

	"github.com/malivvan/tempest/internal/raft"
	"github.com/malivvan/tempest/internal/raft/hclog"
)

func TestTransportRequestPreVote(t *testing.T) {
	transports := newTransports(hclog.NewNullLogger())
	source := transports.AddNode("source", nil)
	target := transports.AddNode("target", nil)

	received := make(chan *raft.RequestPreVoteRequest, 1)
	go func() {
		rpc := <-target.Consumer()
		request, _ := rpc.Command.(*raft.RequestPreVoteRequest)
		received <- request
		rpc.Respond(&raft.RequestPreVoteResponse{Term: 7, Granted: true}, nil)
	}()

	request := &raft.RequestPreVoteRequest{Term: 7}
	var response raft.RequestPreVoteResponse
	if err := source.RequestPreVote("target", "target", request, &response); err != nil {
		t.Fatal(err)
	}
	if got := <-received; got == nil || got.Term != request.Term {
		t.Fatalf("received request = %#v, want term %d", got, request.Term)
	}
	if response.Term != 7 || !response.Granted {
		t.Fatalf("response = %#v, want term 7 and granted", response)
	}
}
