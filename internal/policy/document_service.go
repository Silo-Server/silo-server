package policy

import (
	"context"
	"errors"
)

// DocumentService combines an atomic persisted mutation with its subsequent
// local reload and cross-node notification. Application failures are outcomes,
// never mutation errors that invite replay of an already committed write.
type DocumentService struct {
	store  *PolicyStore
	system *System
	access ManagementAccess
}

// ManagementAccess reports whether the administrator making the current
// request would still reach policy management if pdp decided access.
type ManagementAccess func(ctx context.Context, pdp *PDP) (bool, error)

func NewDocumentService(store *PolicyStore, system *System, access ManagementAccess) *DocumentService {
	return &DocumentService{store: store, system: system, access: access}
}

type DocumentApplyResult struct {
	Persisted bool
	DocumentMutation
	Application ApplyStatus
}

func (s *DocumentService) Activate(ctx context.Context, id, versionID, expected int64) (DocumentApplyResult, error) {
	document, err := s.store.GetDocument(ctx, id)
	if err != nil {
		return DocumentApplyResult{}, err
	}
	version, err := s.store.GetVersion(ctx, id, versionID)
	if err != nil {
		return DocumentApplyResult{}, err
	}
	if err := s.guardManagementAccess(ctx, document.Domain, version); err != nil {
		return DocumentApplyResult{}, err
	}
	mutation, err := s.store.ActivateIfRevision(ctx, id, versionID, expected, s.system.EvalTimeout())
	if err != nil {
		return DocumentApplyResult{}, err
	}
	return s.apply(ctx, mutation), nil
}
func (s *DocumentService) SetEnabled(ctx context.Context, id int64, enabled bool, expected int64) (DocumentApplyResult, error) {
	if enabled {
		snapshot, err := s.store.GetDocumentSnapshot(ctx, id)
		if err != nil {
			return DocumentApplyResult{}, err
		}
		if snapshot.ActiveVersion != nil {
			if err := s.guardManagementAccess(ctx, snapshot.Document.Domain, *snapshot.ActiveVersion); err != nil {
				return DocumentApplyResult{}, err
			}
		}
		// Enable the version checked here, not one activated since.
		if expected == AnyDocumentRevision {
			expected = snapshot.Document.Revision
		}
	}
	mutation, err := s.store.SetEnabledIfRevision(ctx, id, enabled, expected, s.system.EvalTimeout())
	if err != nil {
		return DocumentApplyResult{}, err
	}
	return s.apply(ctx, mutation), nil
}

// guardManagementAccess refuses version when the policy it would produce denies
// the current administrator the requests that manage policies, including the one
// that would turn it off again. The candidate runs in a throwaway engine with
// the other enabled sources; nothing is logged as a decision. A version that
// does not compile is left to the store, which refuses it.
func (s *DocumentService) guardManagementAccess(ctx context.Context, domain string, version Version) error {
	if !version.CompiledOK {
		return nil
	}
	if s.access == nil {
		return errors.New("policy management access check unavailable")
	}
	sources, generation, err := simulationSources(ctx, s.store)
	if err != nil {
		return err
	}
	if err := CompileCheck(ctx, domain, version.RegoSource); err != nil {
		return err
	}
	sources[domain] = ActiveSource{DocumentID: version.DocumentID, VersionID: version.ID, Source: version.RegoSource}
	engine, err := NewEngineWithCustom(ctx, sources, WithRevision(generation), WithEvalTimeout(s.system.EvalTimeout()))
	if err != nil {
		return err
	}
	allowed, err := s.access(ctx, NewPDP(engine))
	if err != nil {
		return err
	}
	if !allowed {
		return ErrPolicyLocksOutAdmin
	}
	return nil
}

func (s *DocumentService) apply(ctx context.Context, mutation DocumentMutation) DocumentApplyResult {
	result := DocumentApplyResult{Persisted: true, DocumentMutation: mutation}
	if s.system == nil {
		result.Application.LocalReloadErr = errors.New("policy system unavailable")
	} else {
		result.Application = s.system.ApplyChanged(ctx)
	}
	return result
}
