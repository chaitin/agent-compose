package api

import (
	"context"
	"errors"

	"connectrpc.com/connect"

	"github.com/chaitin/agent-compose/internal/projects"
	"github.com/chaitin/agent-compose/pkg/apierror"
	"github.com/chaitin/agent-compose/pkg/images"
)

// ConnectErrorForProject maps a project write failure. The effect comes from
// the not-applied marker so an unclassified failure reports UNKNOWN. It shares
// the domain-mapper skeleton and supplies only the project sentinel table.
func ConnectErrorForProject(err error) error {
	if err == nil {
		return nil
	}
	return connectErrorForProjectWith(err, apierror.EffectFor(err), true)
}

// connectErrorForProjectRead maps a read-only project RPC failure (such as
// ValidateProject), carrying the project reason without a write effect.
func connectErrorForProjectRead(err error) error {
	if err == nil {
		return nil
	}
	return connectErrorForProjectWith(err, apierror.EffectUnspecified, false)
}

func connectErrorForProjectWith(err error, effect apierror.Effect, upgradeUnspecified bool) error {
	var failure *apierror.Failure
	if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) &&
		errors.As(err, &failure) && failure.Reason == apierror.ReasonNetworkPolicyRejected {
		// Unwrap failure.Err so errorContractInterceptor.translateError sees
		// the attached errdetail rather than re-matching *apierror.Failure and
		// double-wrapping the Connect error message.
		cause := failure.Err
		if cause == nil {
			cause = errors.New(failure.Error())
		}
		if effect == apierror.EffectNotApplied {
			cause = apierror.NotApplied(cause)
		}
		return NewOperationError(connect.CodeInvalidArgument, apierror.ReasonNetworkPolicyRejected, effect, cause)
	}
	return connectErrorForDomainWith(err, ResourceProject, effect, upgradeUnspecified, classifyProjectError)
}

func classifyProjectError(err error, kind ResourceKind) (connect.Code, apierror.Reason) {
	switch {
	case errors.Is(err, context.Canceled):
		return connect.CodeCanceled, apierror.ReasonOperationCanceled
	case errors.Is(err, context.DeadlineExceeded):
		return connect.CodeDeadlineExceeded, apierror.ReasonOperationTimeout
	case errors.Is(err, projects.ErrRevisionConflict):
		return connect.CodeAborted, apierror.ReasonRevisionConflict
	case errors.Is(err, projects.ErrVolumeNotFound):
		return connect.CodeNotFound, apierror.ReasonVolumeNotFound
	case errors.Is(err, projects.ErrVolumeUnavailable):
		return connect.CodeUnavailable, apierror.ReasonVolumeUnavailable
	case errors.Is(err, images.ErrImageNotFound):
		return connect.CodeUnavailable, apierror.ReasonImageNotFound
	case errors.Is(err, images.ErrPullFailed):
		return connect.CodeUnavailable, apierror.ReasonImagePullFailed
	case errors.Is(err, images.ErrInvalidReference):
		return connect.CodeInvalidArgument, apierror.ReasonImageReferenceInvalid
	case errors.Is(err, images.ErrInspectFailed):
		return connect.CodeUnavailable, apierror.ReasonImageBackendUnavailable
	case errors.Is(err, projects.ErrUnavailable):
		// The apply path raises ErrUnavailable for dependency failures that
		// have no more specific sentinel.
		return connect.CodeUnavailable, apierror.ReasonInternal
	case errors.Is(err, projects.ErrInvalidRequest):
		return connect.CodeInvalidArgument, apierror.ReasonInvalidRequest
	case errors.Is(err, projects.ErrUnimplemented):
		return connect.CodeUnimplemented, apierror.ReasonUnsupported
	default:
		return classifyDomainError(err, kind)
	}
}
