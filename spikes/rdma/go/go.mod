module github.com/nvcnvn/rock-solid/spikes/rdma

go 1.27

require (
	github.com/ebitengine/purego v0.11.3
	github.com/nvcnvn/rock-solid v0.0.0-00010101000000-000000000000
	golang.org/x/sys v0.49.0
)

require (
	github.com/gogo/protobuf v1.3.2 // indirect
	github.com/golang/protobuf v1.5.4 // indirect
	github.com/klauspost/cpuid/v2 v2.2.10 // indirect
	github.com/zeebo/xxh3 v1.1.0 // indirect
	go.etcd.io/raft/v3 v3.6.0 // indirect
	google.golang.org/protobuf v1.33.0 // indirect
)

replace github.com/nvcnvn/rock-solid => ../../..

replace go.etcd.io/raft/v3 => ../../../third_party/raft
