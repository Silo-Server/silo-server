// Command requestplugin is a test fixture: a request system that orders each
// title once from an outside service, whose address is in outside.txt next to
// the binary. When a file named after one of its crash points appears there, it
// removes the file and exits at that point.
package main

import (
	"context"
	_ "embed"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	sdkruntime "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtime"
)

//go:embed manifest.json
var manifestJSON []byte

const (
	waiting = pluginv1.RequestPhase_REQUEST_PHASE_WAITING
	working = pluginv1.RequestPhase_REQUEST_PHASE_WORKING
	done    = pluginv1.RequestPhase_REQUEST_PHASE_DONE

	// orderTimeout bounds the outside call. The record comes back well after
	// it, so nobody looks the order up while it may still be on its way.
	orderTimeout = time.Second
	orderAgain   = 3 * time.Second
)

var outside = http.Client{Timeout: orderTimeout}

type system struct {
	pluginv1.UnimplementedRequestSystemServer
}

func beside(name string) string { return filepath.Join(filepath.Dir(os.Args[0]), name) }

// dieAt exits when the test asked for a crash here.
func dieAt(point string) {
	if os.Remove(beside(point)) == nil {
		os.Exit(3)
	}
}

func (system) Act(ctx context.Context, req *pluginv1.RequestActionRequest) (*pluginv1.RequestActionResponse, error) {
	var write *pluginv1.RequestRecordWrite
	switch req.GetKind() {
	case pluginv1.RequestActionKind_REQUEST_ACTION_KIND_CREATE:
		write = &pluginv1.RequestRecordWrite{Write: &pluginv1.RequestRecordWrite_Create{Create: &pluginv1.RequestRecord{
			Title: req.GetTitle(), Phase: waiting, Label: "Requested", DueAt: timestamppb.Now(),
			UniqueKeys: []string{"movie:" + req.GetTitle().GetExternalIds()["tmdb"]},
		}}}
	case pluginv1.RequestActionKind_REQUEST_ACTION_KIND_APPROVE:
		records, err := sdkruntime.Host().RequestSystem().GetRecords(ctx, []string{req.GetRecordId()})
		if err != nil || len(records) != 1 {
			return nil, fmt.Errorf("read %s: %d records, %w", req.GetRecordId(), len(records), err)
		}
		write = update(records[0], func(r *pluginv1.RequestRecord) { r.Phase, r.Label, r.DueAt = working, "Approved", timestamppb.Now() })
	default:
		return nil, fmt.Errorf("unexpected action %s", req.GetKind())
	}
	records, problem, err := sdkruntime.Host().RequestSystem().Commit(ctx, []*pluginv1.RequestRecordWrite{write}, req.GetActToken())
	if err != nil {
		return nil, err
	}
	if problem != nil {
		code := strings.ToLower(strings.TrimPrefix(problem.GetCode().String(), "REQUEST_COMMIT_PROBLEM_CODE_"))
		return &pluginv1.RequestActionResponse{Result: &pluginv1.RequestActionResponse_Refused{
			Refused: &pluginv1.RequestRefused{Code: code, Message: "Refused."},
		}}, nil
	}
	dieAt("die-after-commit")
	return &pluginv1.RequestActionResponse{Result: &pluginv1.RequestActionResponse_Done{
		Done: &pluginv1.RequestDone{RecordIds: []string{records[0].GetId()}},
	}}, nil
}

func (system) Handle(ctx context.Context, req *pluginv1.HandleRequestEventsRequest) (*pluginv1.HandleRequestEventsResponse, error) {
	out := &pluginv1.HandleRequestEventsResponse{}
	for _, event := range req.GetEvents() {
		if err := advance(ctx, event.GetRecordDue().GetId()); err != nil {
			fmt.Fprintln(os.Stderr, "advance:", err)
			continue
		}
		out.HandledIds = append(out.HandledIds, event.GetId())
	}
	return out, nil
}

// advance does the record's next step. Its intent is saved before the order
// goes out, so whoever continues after a crash looks the order up first.
func advance(ctx context.Context, id string) error {
	records, err := sdkruntime.Host().RequestSystem().GetRecords(ctx, []string{id})
	if err != nil || len(records) == 0 {
		return err // gone with its account
	}
	record := records[0]
	if record.GetApproval() == pluginv1.RequestApproval_REQUEST_APPROVAL_PENDING {
		_, err := save(ctx, record, func(r *pluginv1.RequestRecord) { r.DueAt = nil })
		return err
	}
	ordered := false
	if string(record.GetData()) == "ordering" {
		if ordered, err = call(ctx, http.MethodGet, id); err != nil {
			return err
		}
	}
	if !ordered {
		if record, err = save(ctx, record, func(r *pluginv1.RequestRecord) {
			r.Phase, r.Label, r.Data, r.DueAt = working, "Ordering", []byte("ordering"), timestamppb.New(time.Now().Add(orderAgain))
		}); err != nil {
			return err
		}
		dieAt("die-before-order")
		if _, err := call(ctx, http.MethodPost, id); err != nil {
			return err
		}
		dieAt("die-after-order")
	}
	_, err = save(ctx, record, func(r *pluginv1.RequestRecord) { r.Phase, r.Label, r.Data, r.DueAt = done, "Available", nil, nil })
	return err
}

func update(record *pluginv1.RequestRecord, change func(*pluginv1.RequestRecord)) *pluginv1.RequestRecordWrite {
	next := proto.CloneOf(record)
	change(next)
	return &pluginv1.RequestRecordWrite{Write: &pluginv1.RequestRecordWrite_Update{Update: next}}
}

func save(ctx context.Context, record *pluginv1.RequestRecord, change func(*pluginv1.RequestRecord)) (*pluginv1.RequestRecord, error) {
	records, problem, err := sdkruntime.Host().RequestSystem().Commit(ctx, []*pluginv1.RequestRecordWrite{update(record, change)}, "")
	if err != nil {
		return nil, err
	}
	if problem != nil {
		return nil, fmt.Errorf("save %s: %s", record.GetId(), problem.GetCode())
	}
	return records[0], nil
}

// call orders (POST) or looks up (GET) the order named key.
func call(ctx context.Context, method, key string) (bool, error) {
	address, err := os.ReadFile(beside("outside.txt"))
	if err != nil {
		return false, err
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSpace(string(address))+"/orders/"+key, nil)
	if err != nil {
		return false, err
	}
	resp, err := outside.Do(req)
	if err != nil {
		return false, err
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode == http.StatusOK, nil
}

func main() {
	sdkruntime.ServeManifestWithOptions(manifestJSON, "0.1.0", sdkruntime.CapabilityServers{}, sdkruntime.WithRequestSystem(system{}))
}
