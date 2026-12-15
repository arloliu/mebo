module github.com/arloliu/mebo/tests/fbscompare

go 1.25.0

require (
	github.com/arloliu/mebo v1.1.0
	github.com/google/flatbuffers v25.9.23+incompatible
	github.com/stretchr/testify v1.12.1
)

require (
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/klauspost/compress v1.21.0 // indirect
	github.com/pierrec/lz4/v4 v4.1.35 // indirect
	go.yaml.in/yaml/v3 v3.0.5 // indirect
	golang.org/x/sys v0.47.0 // indirect
)

replace github.com/arloliu/mebo => ../../
