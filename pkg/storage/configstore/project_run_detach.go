package configstore

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	entsql "entgo.io/ent/dialect/sql"

	"github.com/chaitin/agent-compose/ent/dao"
	"github.com/chaitin/agent-compose/ent/dao/projectrun"
	"github.com/chaitin/agent-compose/ent/dao/projectruncompletion"
	domain "github.com/chaitin/agent-compose/pkg/model"
)

// RecordDetachedProjectRun commits the journal identity and capability binding
// together before the supervisor starts the guest task.
func (s *projectStore) RecordDetachedProjectRun(ctx context.Context, run domain.ProjectRunRecord, binding domain.DetachedRunCapability) error {
	var data []byte
	if binding.Scope != "" {
		var err error
		data, err = json.Marshal(binding)
		if err != nil {
			return fmt.Errorf("encode detached run capability binding: %w", err)
		}
	}
	update := s.client.ProjectRun.Update().Where(
		projectrun.IDEQ(run.RunID), projectrun.SandboxIDEQ(run.SandboxID),
		projectrun.StatusEQ(domain.ProjectRunStatusRunning), projectrun.DetachEQ(0), withoutStagedCompletion,
	).
		SetExecutionID(run.ExecutionID).
		SetDetach(1).
		SetDetachKind(run.DetachKind).
		SetDeadline(domain.NonZeroTimeUnixMilli(run.Deadline)).
		SetDetachedCapabilityJSON(string(data)).
		SetUpdatedAt(time.Now().UTC().Unix())
	if binding.TokenHash != "" {
		update.SetDetachedCapabilityTokenHash(binding.TokenHash)
	} else {
		update.ClearDetachedCapabilityTokenHash()
	}
	n, err := update.Save(ctx)
	if err != nil {
		return fmt.Errorf("record detached project run: %w", err)
	}
	if n == 0 {
		return domain.ClassifyError(domain.ErrFailedPrecondition, "detached project run is no longer running on this sandbox", nil)
	}
	return nil
}

func (s *projectStore) ResolveDetachedRunCapability(ctx context.Context, digest string) (domain.DetachedRunCapability, error) {
	run, err := s.client.ProjectRun.Query().Where(
		projectrun.DetachedCapabilityTokenHashEQ(digest),
		projectrun.StatusEQ(domain.ProjectRunStatusRunning), projectrun.DetachEQ(1), projectrun.ExecutionIDNEQ(""), withoutStagedCompletion,
		projectrun.Or(projectrun.DeadlineEQ(0), projectrun.DeadlineGT(time.Now().UTC().UnixMilli())),
	).Select(projectrun.FieldSandboxID, projectrun.FieldProjectID, projectrun.FieldDetachedCapabilityJSON).Only(ctx)
	if dao.IsNotFound(err) {
		return domain.DetachedRunCapability{}, domain.ClassifyError(domain.ErrNotFound, "capability token not found", nil)
	}
	if err != nil {
		return domain.DetachedRunCapability{}, fmt.Errorf("load detached run capability binding: %w", err)
	}
	var binding domain.DetachedRunCapability
	if err := json.Unmarshal([]byte(run.DetachedCapabilityJSON), &binding); err != nil {
		return domain.DetachedRunCapability{}, fmt.Errorf("decode detached run capability binding: %w", err)
	}
	binding.SandboxID = run.SandboxID
	binding.ProjectID = run.ProjectID
	return binding, nil
}

func (s *projectStore) DetachedRunCapabilityScope(ctx context.Context, runID, executionID string) (string, error) {
	run, err := s.client.ProjectRun.Query().Where(projectrun.IDEQ(runID), projectrun.ExecutionIDEQ(executionID)).
		Select(projectrun.FieldDetachedCapabilityJSON).Only(ctx)
	if dao.IsNotFound(err) || (err == nil && run.DetachedCapabilityJSON == "") {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("load detached run capability scope: %w", err)
	}
	var binding domain.DetachedRunCapability
	if err := json.Unmarshal([]byte(run.DetachedCapabilityJSON), &binding); err != nil {
		return "", fmt.Errorf("decode detached run capability binding: %w", err)
	}
	return binding.Scope, nil
}

// Kept as SQL: an anti-join on the completion table; ent has no edge between
// the mirrored tables. A staged terminal outcome precedes the final status.
func withoutStagedCompletion(run *entsql.Selector) {
	completion := entsql.Table(projectruncompletion.Table)
	run.Where(entsql.NotExists(entsql.Select(completion.C(projectruncompletion.FieldID)).From(completion).
		Where(entsql.ColumnsEQ(completion.C(projectruncompletion.FieldID), run.C(projectrun.FieldID)))))
}
