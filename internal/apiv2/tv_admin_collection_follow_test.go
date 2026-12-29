package apiv2

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// TestAdminTVCollectionFollowsASourceGroup pins the two ways a collection
// is made from a source group: one that follows it and one that copies it
// once, that a creation asks for at most one of them, and that a following
// collection can be made an ordinary one.
func TestAdminTVCollectionFollowsASourceGroup(t *testing.T) {
	lineup := newFakeAdminTV()
	h := adminTVTestHandler(t, lineup)
	collections := adminTV + "/collections"

	problem := requireProblem(t, do(t, h, http.MethodPost, collections,
		`{"name":"News","follows":{"source_id":"src-1","group":"News"},"from_group":{"source_id":"src-1","group":"News"}}`, actingRequestAdmin), TypeValidationFailed)
	if len(problem.Errors) != 1 || problem.Errors[0].Location != "body.from_group" {
		t.Fatalf("follows with from_group: errors %+v", problem.Errors)
	}
	if len(lineup.writes) != 0 {
		t.Fatalf("a refused creation reached the store: %q", lineup.writes)
	}

	rec := do(t, h, http.MethodPost, collections, `{"name":"News","follows":{"source_id":"src-1","group":"News"}}`, actingRequestAdmin)
	var following AdminTVCollection
	decodeBody(t, rec.Body, &following)
	if rec.Code != http.StatusCreated || following.Follows == nil || following.Follows.SourceID != "src-1" ||
		following.Follows.Group != "News" || following.Follows.State != "following" || following.ChannelOrder != "number" {
		t.Fatalf("following collection = %d %s", rec.Code, rec.Body.String())
	}

	star := with(actingRequestAdmin, "If-Match", "*")
	unfollow := collections + "/" + string(following.ID) + "/follows"
	if rec = do(t, h, http.MethodDelete, unfollow, "", star); rec.Code != http.StatusNoContent {
		t.Fatalf("unfollow = %d %s", rec.Code, rec.Body.String())
	}
	var ordinary AdminTVCollection
	decodeBody(t, do(t, h, http.MethodGet, collections+"/"+string(following.ID), "", actingRequestAdmin).Body, &ordinary)
	if ordinary.Follows != nil || ordinary.ETag == following.ETag {
		t.Fatalf("unfollowed = %+v", ordinary)
	}
	if p := requireProblem(t, do(t, h, http.MethodDelete, unfollow, "", star), TypeValidationFailed); !strings.Contains(p.Detail, "follows no source group") {
		t.Errorf("unlinking a collection that is not linked says %q", p.Detail)
	}
	requireProblem(t, do(t, h, http.MethodDelete, unfollow, "", actingRequestAdmin), TypePreconditionRequired)
	// A group too large for a collection of its own stays linked, and says so.
	large := adminTVTestHandler(t, newFakeAdminTV())
	rec = do(t, large, http.MethodPost, collections, `{"name":"All","follows":{"source_id":"src-1","group":"Everything"}}`, actingRequestAdmin)
	var everything AdminTVCollection
	decodeBody(t, rec.Body, &everything)
	tooLarge := requireProblem(t, do(t, large, http.MethodDelete, collections+"/"+string(everything.ID)+"/follows", "", star), TypeValidationFailed)
	if !strings.Contains(tooLarge.Detail, "10000") {
		t.Errorf("unlinking a group too large to hold says %q", tooLarge.Detail)
	}

	lineup.collections = nil
	rec = do(t, h, http.MethodPost, collections, `{"name":"Sport","from_group":{"source_id":"src-1","group":"Sport"}}`, actingRequestAdmin)
	var copied AdminTVCollection
	decodeBody(t, rec.Body, &copied)
	if rec.Code != http.StatusCreated || copied.Follows != nil || copied.ChannelOrder != "number" {
		t.Fatalf("copied collection = %d %s", rec.Code, rec.Body.String())
	}
	want := []string{"create collection News", "unfollow collection col-new", "create collection Sport from src-1/Sport"}
	if !slices.Equal(lineup.writes, want) {
		t.Errorf("writes = %q, want %q", lineup.writes, want)
	}
}

// adminTVCollectionFollowFixtureCases are the fixtures of collections made
// from a source group, a group of their own listed last.
func adminTVCollectionFollowFixtureCases() []fixtureCase {
	c := adminTVFixtureCase
	star := with(actingRequestAdmin, "If-Match", "*")
	unfollow := c("admin_tv_collection_unfollowed", "unfollowAdminTVCollection", http.MethodDelete, "/tv/collections/col-1/follows", "", star, http.StatusNoContent, "",
		"Making a collection that follows a source group an ordinary one: no body. It keeps the channels it holds now; read it again for its validator.")
	unfollow.deps = func(_ *testing.T, deps *Dependencies) {
		lineup := newFakeAdminTV()
		lineup.collections[0].Groups = []tv.CollectionGroup{{SourceID: "src-1", Group: "News"}}
		lineup.collections[0].ChannelOrder = tv.ChannelOrderNumber
		deps.AdminTV = lineup
	}
	return []fixtureCase{
		c("admin_tv_collection_following_created", "createAdminTVCollection", http.MethodPost, "/tv/collections",
			`{"name":"News","follows":{"source_id":"src-1","group":"News"}}`, actingRequestAdmin, http.StatusCreated, "AdminTVCollection",
			"A collection that follows a source group: its channels are the group's switched-on channels at every read, in number order."),
		c("admin_tv_collection_copied_from_group", "createAdminTVCollection", http.MethodPost, "/tv/collections",
			`{"name":"Sport","from_group":{"source_id":"src-1","group":"Sport"}}`, actingRequestAdmin, http.StatusCreated, "AdminTVCollection",
			"An ordinary collection that starts with a group's switched-on channels: a one-off copy."),
		c("admin_tv_collection_follow_and_copy", "createAdminTVCollection", http.MethodPost, "/tv/collections",
			`{"name":"News","follows":{"source_id":"src-1","group":"News"},"from_group":{"source_id":"src-1","group":"News"}}`, actingRequestAdmin, http.StatusUnprocessableEntity, "",
			"A creation that asks to follow a group and to copy one: refused at body.from_group."),
		unfollow,
		c("admin_tv_collection_contents", "replaceAdminTVCollectionContents", http.MethodPut, "/tv/collections/col-1/contents",
			`{"channel_ids":["ch-1"],"groups":[{"source_id":"src-1","group":"Sport"}],"left_out_channel_ids":["ch-2"]}`, star, http.StatusOK, "AdminTVCollection",
			"A collection of its own channels and a source group it keeps in sync, less one of the group's channels."),
	}
}

// TestAdminTVCollectionChannelsTakeALargeGroupsList pins the size of a
// channel list a replacement takes: as many as a copy or an unlinked group
// may hold (tv.MaxCollectionChannels), so the admin can edit one.
func TestAdminTVCollectionChannelsTakeALargeGroupsList(t *testing.T) {
	lineup := newFakeAdminTV()
	ids := make([]string, 600)
	for i := range ids {
		ids[i] = fmt.Sprintf("big-%d", i)
		lineup.channels = append(lineup.channels, tv.AdminChannel{Channel: tv.Channel{ID: ids[i], Name: ids[i], Enabled: true, Present: true}})
	}
	body, err := json.Marshal(map[string][]string{"channel_ids": ids})
	if err != nil {
		t.Fatal(err)
	}
	h := adminTVTestHandler(t, lineup)
	rec := do(t, h, http.MethodPut, adminTV+"/collections/col-1/channels", string(body), with(actingRequestAdmin, "If-Match", "*"))
	if rec.Code != http.StatusOK {
		t.Fatalf("a list of 600 channels = %d %s", rec.Code, rec.Body.String())
	}
}
