module github.com/malivvan/tempest

go 1.27.4

require (
	github.com/malivvan/binco v1.1.0
	github.com/stretchr/testify v1.12.1
	go.etcd.io/bbolt v1.5.0
)

require (
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
)

replace github.com/stretchr/testify v1.12.1 => ./internal/test
