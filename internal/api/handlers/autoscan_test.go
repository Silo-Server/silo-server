package handlers

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/autoscan"
)

// fakeAutoscanStore answers the calls a webhook delivery makes. Any other
// store call panics on the nil embedded interface.
type fakeAutoscanStore struct {
	autoscanStore
	getSettingsFn  func() (autoscan.Settings, error)
	resolveTokenFn func(string) (autoscan.Source, autoscan.WebhookEndpoint, error)
	touchedSources []string
	webhookErrs    map[string]string
}

func (f *fakeAutoscanStore) GetSettings(context.Context) (autoscan.Settings, error) {
	return f.getSettingsFn()
}

func (f *fakeAutoscanStore) ResolveWebhookToken(_ context.Context, token string) (autoscan.Source, autoscan.WebhookEndpoint, error) {
	return f.resolveTokenFn(token)
}

func (f *fakeAutoscanStore) TouchWebhookReceived(_ context.Context, sourceID string) error {
	f.touchedSources = append(f.touchedSources, sourceID)
	return nil
}

func (f *fakeAutoscanStore) RecordWebhookError(_ context.Context, sourceID, msg string) error {
	if f.webhookErrs == nil {
		f.webhookErrs = map[string]string{}
	}
	f.webhookErrs[sourceID] = msg
	return nil
}

type fakeAutoscanTriggerer struct {
	autoscanTriggerer
	ingested     []autoscan.ChangeIngest
	ingestResult autoscan.IngestResult
	ingestErr    error
}

func (f *fakeAutoscanTriggerer) IngestChanges(_ context.Context, in autoscan.ChangeIngest) (autoscan.IngestResult, error) {
	f.ingested = append(f.ingested, in)
	return f.ingestResult, f.ingestErr
}
