package main

import (
	"context"
	"errors"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/api"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/issues"
	"github.com/Silo-Server/silo-server/internal/notifications"
	"github.com/Silo-Server/silo-server/internal/plugins"
	"github.com/Silo-Server/silo-server/internal/pluginsettings"
	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/serveridentity"
	"github.com/Silo-Server/silo-server/internal/serversettings"
	"github.com/Silo-Server/silo-server/internal/taskmanager"
	"github.com/Silo-Server/silo-server/internal/taskmanager/tasks"
)

// registerIssues builds the issues service and its tracker connections once,
// for the API (deps) and for the background pass every server runs. A commit
// that queues a notice or tracker work runs the pass at once; the task
// manager runs one pass at a time, and the minute schedule is the backstop.
func registerIssues(ctx context.Context, deps *api.Dependencies, taskMgr *taskmanager.TaskManager, pluginSvc *plugins.Service) {
	store := issues.NewStore(deps.DB)
	svc := issues.NewService(store, catalog.NewItemRepository(deps.DB),
		handlers.NewIssuePlaybackSessions(deps.DB, handlers.NewPGPlaybackAdminStore(deps.DB, deps.EventsHub)))
	var trackerPlugins issues.TrackerPlugins
	if pluginSvc != nil {
		trackerPlugins = issueTrackerPlugins{svc: pluginSvc}
	}
	trackers := issues.NewTrackers(store, deps.SecretCipher, trackerPlugins,
		issueRequestServers{repo: mediarequests.NewRepository(deps.DB, deps.SecretCipher), pool: deps.DB})
	if pluginSvc != nil {
		// Intake reads each connection's copy of what its plugin declares, so
		// refresh it whenever plugins change, not only when issue work is due.
		pluginSvc.AddRetryableLifecycleHook(ctx, "issue tracker declarations", trackers.RefreshDeclared)
	}
	var sink issues.NotificationSink
	if notifier := notifications.NewIssueNotifier(deps.Notifications); notifier != nil {
		sink = notifier
	}
	identity := serveridentity.New(serversettings.NewServerSettingsRepo(deps.DB))
	task := tasks.NewIssueWorkTask(issues.NewWorker(svc, sink, issues.NewTrackerWorker(trackers, identity.ServerID, slog.Default())))
	taskMgr.Register(task)
	svc.SetKick(func() {
		go func() { _ = taskMgr.RunTask(ctx, task.Key()) }()
	})
	deps.Issues, deps.IssueTrackers = svc, trackers
}

// issueTrackerPlugins adapts plugins.Service to issues.TrackerPlugins.
type issueTrackerPlugins struct {
	svc *plugins.Service
}

var _ issues.TrackerPlugins = issueTrackerPlugins{}

func issueTrackerInfoOf(t plugins.IssueTracker) issues.TrackerInfo {
	public, secrets := plugins.ConfigSchemaFieldSets(t.ConnectionSchema)
	return issues.TrackerInfo{PluginID: t.PluginID, CapabilityID: t.CapabilityID, DisplayName: t.DisplayName,
		Description: t.Description, Descriptor: t.Descriptor, ConnectionSchema: t.ConnectionSchema,
		Fields: pluginsettings.Fields{Public: public, Secret: secrets}}
}

func (a issueTrackerPlugins) Trackers(ctx context.Context) ([]issues.TrackerInfo, error) {
	trackers, err := a.svc.IssueTrackers(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]issues.TrackerInfo, 0, len(trackers))
	for _, t := range trackers {
		out = append(out, issueTrackerInfoOf(t))
	}
	return out, nil
}

func (a issueTrackerPlugins) Tracker(ctx context.Context, pluginID, capabilityID string) (issues.TrackerInfo, error) {
	t, err := a.svc.IssueTrackerByPluginID(ctx, pluginID, capabilityID)
	if errors.Is(err, plugins.ErrIssueTrackerUnavailable) {
		return issues.TrackerInfo{}, issues.ErrTrackerUnavailable
	}
	if err != nil {
		return issues.TrackerInfo{}, err
	}
	return issueTrackerInfoOf(t), nil
}

func (a issueTrackerPlugins) Client(ctx context.Context, pluginID, capabilityID string) (issues.TrackerClient, error) {
	return a.svc.IssueTrackerClient(ctx, pluginID, capabilityID)
}

// issueRequestServers lets a tracker connection borrow a request server's URL
// and key, naming the plugin the server is bound to.
type issueRequestServers struct {
	repo *mediarequests.Repository
	pool *pgxpool.Pool
}

func (r issueRequestServers) RequestServer(ctx context.Context, id string) (issues.BorrowedServer, error) {
	integration, err := r.repo.GetIntegration(ctx, id)
	if errors.Is(err, mediarequests.ErrNotFound) {
		return issues.BorrowedServer{}, issues.ErrNoRequestServer
	}
	if err != nil {
		return issues.BorrowedServer{}, err
	}
	out := issues.BorrowedServer{BaseURL: integration.BaseURL, APIKey: integration.APIKeyRef, Enabled: integration.Enabled,
		Revision: integration.Revision}
	if integration.InstallationID != nil {
		if err := r.pool.QueryRow(ctx, `SELECT plugin_id FROM plugin_installations WHERE id = $1`, *integration.InstallationID).
			Scan(&out.PluginID); err != nil {
			return issues.BorrowedServer{}, err
		}
	}
	return out, nil
}
