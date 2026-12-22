package api

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/chaitin/agent-compose/pkg/apierror"
	domain "github.com/chaitin/agent-compose/pkg/model"
	"github.com/chaitin/agent-compose/pkg/runs"
	agentcomposev2 "github.com/chaitin/agent-compose/proto/agentcompose/v2"
)

func sendRunAgentStreamStarted(stream *connect.ServerStream[agentcomposev2.StreamAgentRunResponse], run domain.ProjectRunRecord, createdAt time.Time) error {
	if err := stream.Send(runAgentStreamStartedProjection(run, createdAt)); err != nil {
		return fmt.Errorf("%w: %w", runs.ErrRunAgentStreamSend, err)
	}
	return nil
}

func sendRunAgentStreamChunk(stream *connect.ServerStream[agentcomposev2.StreamAgentRunResponse], runID string, chunk domain.ExecChunk, createdAt time.Time) error {
	if err := stream.Send(runAgentStreamChunkProjection(runID, chunk, createdAt)); err != nil {
		return fmt.Errorf("%w: %w", runs.ErrRunAgentStreamSend, err)
	}
	return nil
}

func runAgentStreamStartedProjection(run domain.ProjectRunRecord, createdAt time.Time) *agentcomposev2.StreamAgentRunResponse {
	return &agentcomposev2.StreamAgentRunResponse{
		EventType: agentcomposev2.StreamAgentRunEventType_STREAM_AGENT_RUN_EVENT_TYPE_STARTED,
		Run:       ProjectRunSummaryToProto(run),
		RunId:     run.RunID,
		CreatedAt: FormatProjectTime(createdAt),
		Warnings:  append([]string(nil), run.Warnings...),
	}
}

func runAgentStreamChunkProjection(runID string, chunk domain.ExecChunk, createdAt time.Time) *agentcomposev2.StreamAgentRunResponse {
	return &agentcomposev2.StreamAgentRunResponse{
		EventType:  agentcomposev2.StreamAgentRunEventType_STREAM_AGENT_RUN_EVENT_TYPE_OUTPUT,
		RunId:      runID,
		Chunk:      chunk.Text,
		Stream:     StdioStreamToProto(chunk.Stream),
		CreatedAt:  FormatProjectTime(createdAt),
		Transcript: TranscriptEventFromExecChunk(chunk, createdAt),
	}
}

func runAgentStreamCompletedProjection(run domain.ProjectRunRecord, createdAt time.Time) *agentcomposev2.StreamAgentRunResponse {
	return &agentcomposev2.StreamAgentRunResponse{
		EventType: agentcomposev2.StreamAgentRunEventType_STREAM_AGENT_RUN_EVENT_TYPE_COMPLETED,
		Run:       ProjectRunSummaryToProto(run),
		RunId:     run.RunID,
		CreatedAt: FormatProjectTime(createdAt),
		Warnings:  append([]string(nil), run.Warnings...),
	}
}

func receiveRunAttachInput(receive func() (*agentcomposev2.AttachAgentRunRequest, error)) runs.RunAttachReceiver {
	return func() (runs.RunAttachInput, error) {
		request, err := receive()
		if err != nil {
			return runs.RunAttachInput{}, err
		}
		return runAttachInputFromProto(request), nil
	}
}

func runAttachInputFromProto(request *agentcomposev2.AttachAgentRunRequest) runs.RunAttachInput {
	input := runs.RunAttachInput{ClientFrameID: request.GetClientFrameId()}
	switch frame := request.GetFrame().(type) {
	case *agentcomposev2.AttachAgentRunRequest_Start:
		start := frame.Start
		input.Kind = runs.RunAttachInputStart
		input.RunID = strings.TrimSpace(start.GetRunId())
		switch start.GetDisconnectPolicy() {
		case agentcomposev2.AttachDisconnectPolicy_ATTACH_DISCONNECT_POLICY_DETACH:
			input.DisconnectPolicy = runs.AttachDisconnectDetach
		default:
			input.DisconnectPolicy = runs.AttachDisconnectCancel
		}
		input.Request = runAgentRequestFromProto(start.GetRequest())
		// AttachAgentRun historically ignored request-scoped volume mounts. Keep
		// that compatibility behavior while other run transports map volumes.
		input.Request.Volumes = nil
		input.AttachStdin = start.GetAttachStdin()
		input.TTY = start.GetTty()
		input.Rows = start.GetTerminalSize().GetRows()
		input.Cols = start.GetTerminalSize().GetCols()
		switch start.GetMode() {
		case agentcomposev2.AttachRunMode_ATTACH_RUN_MODE_COMMAND:
			input.Mode = runs.RunAttachModeCommand
		case agentcomposev2.AttachRunMode_ATTACH_RUN_MODE_PROMPT:
			input.Mode = runs.RunAttachModePrompt
		case agentcomposev2.AttachRunMode_ATTACH_RUN_MODE_UNSPECIFIED:
			input.Mode = runs.RunAttachModeUnspecified
		default:
			input.Mode = runs.RunAttachModeInvalid
		}
	case *agentcomposev2.AttachAgentRunRequest_Stdin:
		input.Kind = runs.RunAttachInputStdin
		input.Data = append([]byte(nil), frame.Stdin.GetData()...)
	case *agentcomposev2.AttachAgentRunRequest_StdinEof:
		input.Kind = runs.RunAttachInputStdinEOF
	case *agentcomposev2.AttachAgentRunRequest_Resize:
		input.Kind = runs.RunAttachInputResize
		input.Rows = frame.Resize.GetTerminalSize().GetRows()
		input.Cols = frame.Resize.GetTerminalSize().GetCols()
	case *agentcomposev2.AttachAgentRunRequest_Signal:
		input.Kind = runs.RunAttachInputSignal
		input.Signal = frame.Signal.GetSignal()
	case *agentcomposev2.AttachAgentRunRequest_Cancel:
		input.Kind = runs.RunAttachInputCancel
		input.Reason = frame.Cancel.GetReason()
	case *agentcomposev2.AttachAgentRunRequest_HumanMessage:
		input.Kind = runs.RunAttachInputHumanMessage
		input.Text = frame.HumanMessage.GetText()
		input.Parts = AgentInputPartsFromProto(frame.HumanMessage.GetInput())
	}
	return input
}

func runAgentRequestFromProto(msg *agentcomposev2.RunAgentRequest) runs.RunAgentRequest {
	return runs.RunAgentRequest{
		ProjectID:        msg.GetProjectId(),
		AgentName:        msg.GetAgentName(),
		Prompt:           msg.GetPrompt(),
		Input:            AgentInputPartsFromProto(msg.GetInput()),
		Command:          msg.GetCommand(),
		Source:           ProjectRunSourceFromProto(msg.GetSource()),
		SchedulerID:      msg.GetSchedulerId(),
		TriggerID:        msg.GetTriggerId(),
		PayloadJSON:      msg.GetPayloadJson(),
		ClientRequestID:  msg.GetClientRequestId(),
		CorrelationID:    msg.GetCorrelationId(),
		Env:              msg.GetEnv(),
		SandboxID:        msg.GetSandboxId(),
		Driver:           msg.GetDriver(),
		OutputSchemaJSON: msg.GetOutputSchemaJson(),
		CleanupPolicy:    msg.GetCleanupPolicy(),
		Jupyter:          msg.GetJupyter(),
		Volumes:          volumeMountSpecsFromProto(msg.GetVolumes()),
		Labels:           msg.GetLabels(),
	}
}

func volumeMountSpecsFromProto(values []*agentcomposev2.VolumeMountSpec) []domain.VolumeMountSpec {
	out := make([]domain.VolumeMountSpec, 0, len(values))
	for _, value := range values {
		if value == nil {
			continue
		}
		out = append(out, domain.VolumeMountSpec{
			Type:     VolumeMountTypeText(value.GetType()),
			Source:   value.GetSource(),
			Target:   value.GetTarget(),
			ReadOnly: value.GetReadOnly(),
		})
	}
	return out
}

func runConnectError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, runs.ErrInvalidRequest) {
		// The same sentinel is raised mid-attach (a duplicate start frame), so
		// it is not proof that nothing happened. The StartAgentRun write-order
		// audit has not been done; keep the safe default.
		return NewOperationError(connect.CodeInvalidArgument, apierror.ReasonInvalidRequest, apierror.EffectUnknown, err)
	}
	if errors.Is(err, domain.ErrUnsupported) ||
		errors.Is(err, domain.ErrNotFound) ||
		errors.Is(err, domain.ErrInvalidArgument) ||
		errors.Is(err, domain.ErrRequired) ||
		errors.Is(err, domain.ErrAmbiguous) ||
		errors.Is(err, domain.ErrFailedPrecondition) ||
		errors.Is(err, domain.ErrConflict) ||
		errors.Is(err, domain.ErrReferenced) ||
		errors.Is(err, domain.ErrAlreadyExists) {
		return ConnectErrorForDomainWrite(err, ResourceRun)
	}
	return NewOperationError(connect.CodeInternal, apierror.ReasonInternal, apierror.EffectFor(err), err)
}
