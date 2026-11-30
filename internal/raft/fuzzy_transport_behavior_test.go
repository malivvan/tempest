// Copyright IBM Corp. 2013, 2025
// SPDX-License-Identifier: MPL-2.0

package raft

import (
	"testing"

	"github.com/malivvan/tempest/internal/raft/hclog"
)

func TestTransportRequestPreVote(t *testing.T) {
	checkFuzzy(t)
	transports := newTransports(hclog.NewNullLogger())
	source := transports.AddNode("source", nil)
	target := transports.AddNode("target", nil)

	received := make(chan *RequestPreVoteRequest, 1)
	go func() {
		rpc := <-target.Consumer()
		request, _ := rpc.Command.(*RequestPreVoteRequest)
		received <- request
		rpc.Respond(&RequestPreVoteResponse{Term: 7, Granted: true}, nil)
	}()

	request := &RequestPreVoteRequest{Term: 7}
	var response RequestPreVoteResponse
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
