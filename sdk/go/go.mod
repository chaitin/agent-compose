module github.com/chaitin/agent-compose/sdk/go

go 1.24.0

require (
	connectrpc.com/connect v1.19.2
	github.com/chaitin/agent-compose/proto v0.1.26
	golang.org/x/net v0.38.0
	google.golang.org/protobuf v1.36.12
)

require golang.org/x/text v0.23.0 // indirect

replace github.com/chaitin/agent-compose/proto => ../../proto
