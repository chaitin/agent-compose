package projects

import (
	"github.com/chaitin/agent-compose/pkg/apierror"
	"github.com/chaitin/agent-compose/pkg/deployment"
)

// deploymentMode resolves the daemon deployment mode. A controller built
// without configuration, or a configuration with the zero mode, uses the
// default Docker deployment.
func (c *Controller) deploymentMode() deployment.Mode {
	if c == nil || c.config == nil {
		return deployment.ModeDocker
	}
	return c.config.DeploymentMode.Effective()
}

// validateDeploymentPolicy applies the deployment policy for the controller's
// mode to a normalized project. Deployment-policy errors make the project
// inadmissible; warnings stay advisory and keep SeverityWarning.
func (c *Controller) validateDeploymentPolicy(normalized NormalizedProject) []ValidationIssue {
	if normalized.Spec == nil {
		return nil
	}
	problems := deployment.ValidateProject(c.deploymentMode(), normalized.Spec)
	issues := make([]ValidationIssue, 0, len(problems))
	for _, problem := range problems {
		if problem.Warning {
			issues = append(issues, ValidationIssue{
				Severity: ValidationSeverityWarning,
				Path:     problem.Path,
				Message:  problem.Message,
			})
			continue
		}
		issues = append(issues, ValidationIssue{
			Path:    problem.Path,
			Message: problem.Message,
			Reason:  apierror.ReasonProjectSpecInvalid,
		})
	}
	return issues
}
