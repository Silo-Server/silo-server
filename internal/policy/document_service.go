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
	return s.applyChecked(ctx, func() (DocumentMutation, error) {
		document, err := s.store.GetDocument(ctx, id)
		if err != nil {
			return DocumentMutation{}, err
		}
		version, err := s.store.GetVersion(ctx, id, versionID)
		if err != nil {
			return DocumentMutation{}, err
		}
		checked, err := s.guardManagementAccess(ctx, document.Domain, version)
		if err != nil {
			return DocumentMutation{}, err
		}
		return s.store.activate(ctx, id, versionID, &expected, checked, s.system.EvalTimeout())
	})
}

func (s *DocumentService) SetEnabled(ctx context.Context, id int64, enabled bool, expected int64) (DocumentApplyResult, error) {
	return s.applyChecked(ctx, func() (DocumentMutation, error) {
		witness := expected
		var checked *int64
		if enabled {
			snapshot, err := s.store.GetDocumentSnapshot(ctx, id)
			if err != nil {
				return DocumentMutation{}, err
			}
			if snapshot.ActiveVersion != nil {
				checked, err = s.guardManagementAccess(ctx, snapshot.Document.Domain, *snapshot.ActiveVersion)
				if err != nil {
					return DocumentMutation{}, err
				}
			}
			// Enable the version checked here, not one activated since.
			if witness == AnyDocumentRevision {
				witness = snapshot.Document.Revision
			}
		} else {
			var err error
			if checked, err = s.guardTurnOff(ctx, id); err != nil {
				return DocumentMutation{}, err
			}
		}
		return s.store.setEnabled(ctx, id, enabled, &witness, checked, s.system.EvalTimeout())
	})
}

// applyChecked runs mutate and loads what it committed. It runs mutate again
// when another policy change was committed between its check and its write:
// overrides are compiled together and may read each other, so the check has to
// see that change.
func (s *DocumentService) applyChecked(ctx context.Context, mutate func() (DocumentMutation, error)) (DocumentApplyResult, error) {
	for {
		mutation, err := mutate()
		if errors.Is(err, errGenerationMoved) {
			continue
		}
		if err != nil {
			return DocumentApplyResult{}, err
		}
		return s.apply(ctx, mutation), nil
	}
}

// guardManagementAccess refuses version when the policy it would produce denies
// the current administrator the requests that manage policies, including the one
// that would turn it off again. It returns the policy generation it checked
// against, for the write to hold on to. A version that does not compile is left
// to the store, which refuses it.
func (s *DocumentService) guardManagementAccess(ctx context.Context, domain string, version Version) (*int64, error) {
	if !version.CompiledOK {
		return nil, nil
	}
	sources, generation, err := simulationSources(ctx, s.store)
	if err != nil {
		return nil, err
	}
	if err := CompileCheck(ctx, domain, version.RegoSource); err != nil {
		return nil, err
	}
	sources[domain] = ActiveSource{DocumentID: version.DocumentID, VersionID: version.ID, Source: version.RegoSource}
	return s.checkManagementAccess(ctx, sources, generation)
}

// guardTurnOff is guardManagementAccess for turning a document off: another
// override may allow administrators only while this one defines something. The
// document's own source is never compiled, so a broken one can be turned off,
// and one that isn't running is not judged.
func (s *DocumentService) guardTurnOff(ctx context.Context, id int64) (*int64, error) {
	sources, generation, err := simulationSources(ctx, s.store)
	if err != nil {
		return nil, err
	}
	for domain, source := range sources {
		if source.DocumentID == id {
			delete(sources, domain)
			return s.checkManagementAccess(ctx, sources, generation)
		}
	}
	return &generation, nil
}

// checkManagementAccess decides the current administrator's own request with
// sources in a throwaway engine; nothing is logged as a decision. It returns
// generation when they keep access to policy management.
func (s *DocumentService) checkManagementAccess(ctx context.Context, sources map[string]ActiveSource, generation int64) (*int64, error) {
	if s.access == nil {
		return nil, errors.New("policy management access check unavailable")
	}
	engine, err := NewEngineWithCustom(ctx, sources, WithRevision(generation), WithEvalTimeout(s.system.EvalTimeout()))
	if err != nil {
		return nil, err
	}
	// The engine leaves out a source it can't compile. One it had no time for
	// would run after all, so without it the answer proves nothing.
	for _, skipped := range engine.SkippedSources() {
		if compileErr, ok := errors.AsType[*CompileError](skipped.Err); ok && compileErr.unfinished {
			return nil, compileErr
		}
	}
	allowed, err := s.access(ctx, NewPDP(engine))
	if err != nil {
		return nil, err
	}
	if !allowed {
		return nil, ErrPolicyLocksOutAdmin
	}
	return &generation, nil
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
