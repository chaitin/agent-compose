package capability

import (
	"time"

	"github.com/chaitin/agent-compose/pkg/model"
)

const (
	ProtocolGRPC    = "grpc"
	ProtocolMCP     = "mcp"
	ProtocolConnect = "connect"
)

const (
	// ProjectScopeHeader identifies the project on daemon-wide gateway directory
	// reads and proxied RPCs. ExecutionTypeHeader and ClientRequestIDHeader
	// together correlate those requests with the root execution, not a child
	// Run ID. Project-scoped servers do not receive these three headers.
	ProjectScopeHeader    = "x-octobus-project-id"
	ExecutionTypeHeader   = "x-octobus-execution-type"
	ClientRequestIDHeader = "x-octobus-client-request-id"
	ExtensionHeaderPrefix = "x-octobus-ext-"
	// ExtUsernameHeader maps x-mpi-username like any other trusted extension.
	// A missing username is not inferred from the project owner.
	ExtUsernameHeader = ExtensionHeaderPrefix + "username"
)

// Scope is the optional project and execution context a directory read attaches to
// its request. The zero value sends no context headers, which keeps legacy
// gateways and direct OctoBus deployments on their existing behavior.
type Scope struct {
	Execution      model.RootExecution
	ProjectID      string
	TrustedHeaders []model.TrustedHeader // Validated x-mpi-* headers from the initiating request.
}

type Config struct {
	Addr    string
	Token   string
	Timeout time.Duration
	Scope   Scope
}

type Status struct {
	Configured   bool
	OK           bool
	Status       string
	ServiceCount uint32
	Error        string
}

type Capset struct {
	ID          string
	Name        string
	Description string
	Enabled     bool
}

type Endpoint struct {
	Protocol     string
	Endpoint     string
	MethodPath   string
	Metadata     map[string]string
	ToolName     string
	Procedure    string
	HTTPMethod   string
	ContentTypes []string
}

type Method struct {
	ServiceID               string
	InstanceID              string
	RuntimeMode             string
	MethodFullName          string
	RequestMessageFullName  string
	ResponseMessageFullName string
	BackendInstanceStatus   string
	Endpoints               []Endpoint
}

type Catalog struct {
	CapsetID    string
	Name        string
	Description string
	Methods     []Method
}
