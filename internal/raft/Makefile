DEPS = $(go list -f '{{range .TestImports}}{{.}} {{end}}' ./...)
ENV  = $(shell go env GOPATH)
GO_VERSION  = $(shell go version)
GOLANG_CI_VERSION = v1.19.0

# Look for versions prior to 1.10 which have a different fmt output
# and don't lint with gofmt against them.
ifneq (,$(findstring go version go1.8, $(GO_VERSION)))
	FMT=
else ifneq (,$(findstring go version go1.9, $(GO_VERSION)))
	FMT=
else
    FMT=--enable gofmt
endif

TEST_RESULTS_DIR?=/tmp/test-results

test:
	GOTRACEBACK=all go test $(TESTARGS) -timeout=180s -race .
	GOTRACEBACK=all go test $(TESTARGS) -timeout=180s -tags batchtest -race .

integ: test
	INTEG_TESTS=yes go test $(TESTARGS) -timeout=60s -run=Integ .
	INTEG_TESTS=yes go test $(TESTARGS) -timeout=60s -tags batchtest -run=Integ .

FUZZ_SCENARIOS = 'TestRaft_NoIssueSanity|TestRaft_LeaderPartitions|TestRaft_SlowSendVote|TestRaft_SlowRecvVote|TestRaft_AddMembership|TestRaft_AddRemoveNodesNotLeader|TestRaft_FuzzyRemoveLeader|TestRaft_RemovePartitionedNode|TestRaft_FuzzyLeadershipTransfer|TestTransportRequestPreVote'

fuzz:
	FUZZ_TESTS=yes go test $(TESTARGS) -timeout=20m -run $(FUZZ_SCENARIOS) .
	FUZZ_TESTS=yes go test $(TESTARGS) -timeout=20m -tags batchtest -run $(FUZZ_SCENARIOS) .

deps:
	go get -t -d -v ./...
	echo $(DEPS) | xargs -n1 go get -d

lint:
	gofmt -s -w .
	golangci-lint run -c .golangci-lint.yml $(FMT) .

dep-linter:
	curl -sfL https://install.goreleaser.com/github.com/golangci/golangci-lint.sh | sh -s -- -b $(ENV)/bin $(GOLANG_CI_VERSION)

cov:
	INTEG_TESTS=yes gocov test github.com/malivvan/tempest/internal/raft | gocov-html > /tmp/coverage.html
	open /tmp/coverage.html

.PHONY: test cov integ deps dep-linter lint
