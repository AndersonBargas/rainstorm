module github.com/AndersonBargas/rainstorm/testdata/compatibility/benchmark

go 1.26.0

replace github.com/AndersonBargas/rainstorm/v6 => ../../..

require (
	github.com/AndersonBargas/rainstorm/v5 v5.3.0
	github.com/AndersonBargas/rainstorm/v6 v6.0.0-00010101000000-000000000000
	go.etcd.io/bbolt v1.5.1
)

require golang.org/x/sys v0.45.0 // indirect
