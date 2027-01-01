package portal

import (
	"context"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/requestsystem"
)

// lazyPlugin starts the plugin on its first call, so looking for work does not
// keep an idle plugin running.
type lazyPlugin struct {
	open   func(context.Context) (requestsystem.Plugin, error)
	plugin requestsystem.Plugin
}

func (l *lazyPlugin) opened(ctx context.Context) (requestsystem.Plugin, error) {
	if l.plugin == nil {
		plugin, err := l.open(ctx)
		if err != nil {
			return nil, err
		}
		l.plugin = plugin
	}
	return l.plugin, nil
}

func (l *lazyPlugin) Act(ctx context.Context, req *pluginv1.RequestActionRequest) (*pluginv1.RequestActionResponse, error) {
	plugin, err := l.opened(ctx)
	if err != nil {
		return nil, err
	}
	return plugin.Act(ctx, req)
}

func (l *lazyPlugin) Handle(ctx context.Context, events []*pluginv1.RequestEvent) (*pluginv1.HandleRequestEventsResponse, error) {
	plugin, err := l.opened(ctx)
	if err != nil {
		return nil, err
	}
	return plugin.Handle(ctx, events)
}

func (l *lazyPlugin) FindTitles(ctx context.Context, req *pluginv1.FindRequestTitlesRequest) (*pluginv1.FindRequestTitlesResponse, error) {
	plugin, err := l.opened(ctx)
	if err != nil {
		return nil, err
	}
	return plugin.FindTitles(ctx, req)
}
