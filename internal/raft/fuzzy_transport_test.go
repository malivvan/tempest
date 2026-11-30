// Copyright IBM Corp. 2013, 2025
// SPDX-License-Identifier: MPL-2.0

package raft

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

type appendEntries struct {
	source      string
	target      ServerAddress
	term        uint64
	firstIndex  uint64
	lastIndex   uint64
	commitIndex uint64
}

type transports struct {
	sync.RWMutex
	nodes map[string]*transport
	log   Logger
}

func newTransports(log Logger) *transports {
	return &transports{
		nodes: make(map[string]*transport),
		log:   log,
	}
}

func (tc *transports) AddNode(n string, hooks TransportHooks) *transport {
	t := newTransport(n, tc, hooks)
	t.log = tc.log
	tc.Lock()
	defer tc.Unlock()
	tc.nodes[n] = t
	return t
}

// TransportHooks allow a test to customize the behavior of the transport.
// [if you return an error from a PreXXX call, then the error is returned to the caller, and the RPC never made]
type TransportHooks interface {
	// PreRPC is called before every single RPC call from the transport
	PreRPC(src, target string, r *RPC) error
	// PostRPC is called after the RPC call has been processed by the target, but before the source see's the response
	PostRPC(src, target string, r *RPC, result *RPCResponse) error
	// PreREquestVote is called before sending a RequestVote RPC request.
	PreRequestVote(src, target string, r *RequestVoteRequest) (*RequestVoteResponse, error)
	// PreAppendEntries is called before sending an AppendEntries RPC request.
	PreAppendEntries(src, target string, r *AppendEntriesRequest) (*AppendEntriesResponse, error)
}

type transport struct {
	log        Logger
	transports *transports
	node       string
	ae         []appendEntries

	consumer chan RPC
	hooks    TransportHooks
}

func newTransport(node string, tc *transports, hooks TransportHooks) *transport {
	return &transport{
		node:       node,
		transports: tc,
		hooks:      hooks,
		consumer:   make(chan RPC),
		ae:         make([]appendEntries, 0, 50000),
	}
}

// Consumer returns a channel that can be used to
// consume and respond to RPC requests.
func (t *transport) Consumer() <-chan RPC {
	return t.consumer
}

// LocalAddr is used to return our local address to distinguish from our peers.
func (t *transport) LocalAddr() ServerAddress {
	return ServerAddress(t.node)
}

// wireRPCType reports the rpc type byte a request travels under, mirroring what
// the network transport writes before the frame.
func wireRPCType(req any) (uint8, error) {
	switch req.(type) {
	case *AppendEntriesRequest:
		return rpcAppendEntries, nil
	case *RequestVoteRequest:
		return rpcRequestVote, nil
	case *RequestPreVoteRequest:
		return rpcRequestPreVote, nil
	case *InstallSnapshotRequest:
		return rpcInstallSnapshot, nil
	case *TimeoutNowRequest:
		return rpcTimeoutNow, nil
	default:
		return 0, fmt.Errorf("unexpected request type %T", req)
	}
}

func (t *transport) sendRPC(target string, req interface{}, resp interface{}) error {
	t.transports.RLock()
	tt := t.transports.nodes[target]
	if tt == nil {
		t.log.Info("sendRPC unknown node", "target", target, "transports", t.transports.nodes)
		t.transports.RUnlock()
		return fmt.Errorf("unknown target host %v", target)
	}
	t.transports.RUnlock()
	rc := make(chan RPCResponse, 1)

	// Cross the boundary a real connection would: encode the request with the
	// wire format and decode the bytes again.
	rpcType, err := wireRPCType(req)
	if err != nil {
		t.log.Warn("unexpected request type", "type", Fmt("%T", req), "request", req)
		return err
	}
	payload, err := marshalRPCRequestPayload(rpcType, req)
	if err != nil {
		return err
	}
	cmd, err := unmarshalRPCRequestPayload(rpcType, payload)
	if err != nil {
		return err
	}
	rpc := RPC{RespChan: rc, Command: cmd}
	var result *RPCResponse
	if t.hooks != nil {
		if err := t.hooks.PreRPC(t.node, target, &rpc); err != nil {
			return err
		}
		switch c := cmd.(type) {
		case *RequestVoteRequest:
			hr, err := t.hooks.PreRequestVote(t.node, target, c)
			if hr != nil || err != nil {
				result = &RPCResponse{Response: hr, Error: err}
			}
		case *AppendEntriesRequest:
			hr, err := t.hooks.PreAppendEntries(t.node, target, c)
			if hr != nil || err != nil {
				result = &RPCResponse{Response: hr, Error: err}
			}
		}
	}
	if result == nil {
		tt.consumer <- rpc
		cr := <-rc
		result = &cr
	}

	if t.hooks != nil {
		err := t.hooks.PostRPC(t.node, target, &rpc, result)
		if err != nil {
			result.Error = err
		}
	}
	// Every hook of the transport is complete at this point, so the response
	// crosses the same boundary as the request.
	respPayload, present, err := marshalRPCResponseValue(result.Response)
	if err != nil {
		return err
	}
	if present {
		if err := unmarshalRPCResponseValue(respPayload, resp); err != nil {
			return err
		}
	}
	return result.Error
}

// TimeoutNow implements the Transport interface.
func (t *transport) TimeoutNow(id ServerID, target ServerAddress, args *TimeoutNowRequest, resp *TimeoutNowResponse) error {
	return t.sendRPC(string(target), args, resp)
}

// AppendEntries sends the appropriate RPC to the target node.
func (t *transport) AppendEntries(id ServerID, target ServerAddress, args *AppendEntriesRequest, resp *AppendEntriesResponse) error {
	ae := appendEntries{
		source:      t.node,
		target:      target,
		firstIndex:  firstIndex(args),
		lastIndex:   lastIndex(args),
		commitIndex: args.LeaderCommitIndex,
	}
	if len(t.ae) < cap(t.ae) {
		t.ae = append(t.ae, ae)
	}
	return t.sendRPC(string(target), args, resp)
}

func (t *transport) DumpLog(dir string) {
	fw, _ := os.Create(filepath.Join(dir, t.node+".transport"))
	w := bufio.NewWriter(fw)
	for i := range t.ae {
		e := &t.ae[i]
		fmt.Fprintf(w, "%v -> %v\t%8d - %8d : %8d\n", e.source, e.target, e.firstIndex, e.lastIndex, e.commitIndex)
	}
	w.Flush()
	fw.Close()
}

func firstIndex(a *AppendEntriesRequest) uint64 {
	if len(a.Entries) == 0 {
		return 0
	}
	return a.Entries[0].Index
}

func lastIndex(a *AppendEntriesRequest) uint64 {
	if len(a.Entries) == 0 {
		return 0
	}
	return a.Entries[len(a.Entries)-1].Index
}

// RequestVote sends the appropriate RPC to the target node.
func (t *transport) RequestVote(id ServerID, target ServerAddress, args *RequestVoteRequest, resp *RequestVoteResponse) error {
	return t.sendRPC(string(target), args, resp)
}

// RequestPreVote sends the appropriate RPC to the target node.
func (t *transport) RequestPreVote(id ServerID, target ServerAddress, args *RequestPreVoteRequest, resp *RequestPreVoteResponse) error {
	return t.sendRPC(string(target), args, resp)
}

// InstallSnapshot is used to push a snapshot down to a follower. The data is read from
// the ReadCloser and streamed to the client.
func (t *transport) InstallSnapshot(id ServerID, target ServerAddress, args *InstallSnapshotRequest, resp *InstallSnapshotResponse, data io.Reader) error {
	t.log.Debug("INSTALL SNAPSHOT *************************************")
	return errors.New("huh")
}

// EncodePeer is used to serialize a peer name.
func (t *transport) EncodePeer(id ServerID, p ServerAddress) []byte {
	return []byte(p)
}

// DecodePeer is used to deserialize a peer name.
func (t *transport) DecodePeer(p []byte) ServerAddress {
	return ServerAddress(p)
}

// SetHeartbeatHandler is used to setup a heartbeat handler
// as a fast-pass. This is to avoid head-of-line blocking from
// disk IO. If a Transport does not support this, it can simply
// ignore the call, and push the heartbeat onto the Consumer channel.
func (t *transport) SetHeartbeatHandler(cb func(rpc RPC)) {
}

// AppendEntriesPipeline returns an interface that can be used to pipeline
// AppendEntries requests.
func (t *transport) AppendEntriesPipeline(id ServerID, target ServerAddress) (AppendPipeline, error) {
	p := &pipeline{
		t:        t,
		id:       id,
		target:   target,
		work:     make(chan *appendEntry, 100),
		consumer: make(chan AppendFuture, 100),
	}
	go p.run()
	return p, nil
}

type appendEntry struct {
	req      *AppendEntriesRequest
	res      *AppendEntriesResponse
	start    time.Time
	err      error
	ready    chan error
	consumer chan AppendFuture
}

func (e *appendEntry) Request() *AppendEntriesRequest {
	return e.req
}

func (e *appendEntry) Response() *AppendEntriesResponse {
	<-e.ready
	return e.res
}

func (e *appendEntry) Start() time.Time {
	return e.start
}

func (e *appendEntry) Error() error {
	<-e.ready
	return e.err
}

func (e *appendEntry) Respond(err error) {
	e.err = err
	close(e.ready)
	e.consumer <- e
}

type pipeline struct {
	t        *transport
	target   ServerAddress
	id       ServerID
	work     chan *appendEntry
	consumer chan AppendFuture
}

func (p *pipeline) run() {
	for ap := range p.work {
		err := p.t.AppendEntries(p.id, p.target, ap.req, ap.res)
		ap.Respond(err)
	}
}

// AppendEntries is used to add another request to the pipeline.
// The send may block which is an effective form of back-pressure.
func (p *pipeline) AppendEntries(args *AppendEntriesRequest, resp *AppendEntriesResponse) (AppendFuture, error) {
	e := &appendEntry{
		req:      args,
		res:      resp,
		start:    time.Now(),
		ready:    make(chan error),
		consumer: p.consumer,
	}
	p.work <- e
	return e, nil
}

func (p *pipeline) Consumer() <-chan AppendFuture {
	return p.consumer
}

// Closes pipeline and cancels all inflight RPCs
func (p *pipeline) Close() error {
	close(p.work)
	return nil
}
