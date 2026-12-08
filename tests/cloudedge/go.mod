module github.com/vincent-vinf/confhub/tests/cloudedge

go 1.25

require github.com/vincent-vinf/confhub/sdk/go v0.0.0

require (
	github.com/gorilla/websocket v1.5.3 // indirect
	github.com/klauspost/compress v1.18.0 // indirect
	github.com/nats-io/nats.go v1.47.0 // indirect
	github.com/nats-io/nkeys v0.4.11 // indirect
	github.com/nats-io/nuid v1.0.1 // indirect
	golang.org/x/crypto v0.37.0 // indirect
	golang.org/x/sys v0.32.0 // indirect
)

replace github.com/vincent-vinf/confhub/sdk/go => ../../sdk/go
