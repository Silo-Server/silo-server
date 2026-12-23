package apiv2

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/auth"
)

// The access group of a signup code over the wire: creation and its retry, an
// update that omits, clears or sets it, refused values, and the group delete
// it blocks.
func TestAdminInviteCodeAccessGroupDB(t *testing.T) {
	pool := signInLinkSchema(t)
	ctx := t.Context()
	if _, err := pool.Exec(ctx, `CREATE TABLE invite_codes (LIKE public.invite_codes INCLUDING ALL);
		ALTER TABLE invite_codes ADD CONSTRAINT invite_codes_access_group_id_fkey
			FOREIGN KEY (access_group_id) REFERENCES access_groups(id) ON DELETE RESTRICT`); err != nil {
		t.Fatal(err)
	}
	var group string
	if err := pool.QueryRow(ctx, `INSERT INTO access_groups (name, configuration_revision) VALUES ('Guests', 1) RETURNING id::text`).Scan(&group); err != nil {
		t.Fatal(err)
	}
	deps := parityDeps(false)
	deps.AdminInviteCodes = auth.NewInviteCodeRepository(pool)
	deps.AdminAccessGroups = handlers.NewAccessGroupHandler(access.NewGroupStore(pool))
	h := NewHandler(deps)
	const path = Prefix + "/admin/invite-codes"
	admin := with(bearer(adminToken), "X-Profile-Id", "p-primary")

	create := func(code, member string) string {
		return fmt.Sprintf(`{"code":%q,"label":"Friends","max_uses":3%s}`, code, member)
	}
	named := `,"access_group_id":"` + group + `"`
	rec := do(t, h, http.MethodPost, path, create("GUESTS", named), admin)
	var row AdminInviteCode
	if err := json.Unmarshal(rec.Body.Bytes(), &row); err != nil || rec.Code != http.StatusCreated || row.AccessGroupID == nil || string(*row.AccessGroupID) != group {
		t.Fatalf("create = %d %s", rec.Code, rec.Body)
	}
	if rec = do(t, h, http.MethodPost, path, create("GUESTS", named), admin); rec.Code != http.StatusCreated {
		t.Fatalf("retry = %d %s", rec.Code, rec.Body)
	}
	requireProblem(t, do(t, h, http.MethodPost, path, create("GUESTS", ""), admin), TypeConflict)

	stored := func(want string) {
		t.Helper()
		var got string
		if err := pool.QueryRow(ctx, `SELECT coalesce(access_group_id::text, 'null') FROM invite_codes WHERE id = $1`, string(row.ID)).Scan(&got); err != nil || got != want {
			t.Fatalf("stored group = %s (%v), want %s", got, err, want)
		}
	}
	for _, step := range []struct{ body, want string }{
		{`{"label":"Friends"}`, group},
		{`{"access_group_id":null}`, "null"},
		{`{"label":"Friends"}`, "null"},
		{`{"access_group_id":"` + group + `"}`, group},
	} {
		if rec := do(t, h, http.MethodPut, path+"/"+string(row.ID), step.body, admin); rec.Code != http.StatusNoContent {
			t.Fatalf("update %s = %d %s", step.body, rec.Code, rec.Body)
		}
		stored(step.want)
	}
	// "999999999" is well formed but names no group; the foreign key answers.
	for _, value := range []string{`2`, `["2"]`, `"0"`, `"-1"`, `"99999999999999999999"`, `"999999999"`} {
		for method, target := range map[string]string{http.MethodPost: path, http.MethodPut: path + "/" + string(row.ID)} {
			body := `{"access_group_id":` + value + `}`
			if method == http.MethodPost {
				body = create("REFUSED", `,"access_group_id":`+value)
			}
			problem := requireProblem(t, do(t, h, method, target, body, admin), TypeValidationFailed)
			if len(problem.Errors) == 0 || !strings.HasPrefix(problem.Errors[0].Location, "body.access_group_id") {
				t.Fatalf("%s %s errors = %+v, want body.access_group_id", method, value, problem.Errors)
			}
		}
	}
	stored(group)

	remove := with(admin, "If-Match", "*")
	// The refusal names codes by label. A code is a credential, so one without
	// a label, or whose label repeats the code, is only counted.
	for _, step := range []struct{ label, want string }{{"Friends", "(Friends)"}, {" ", "(1 without a label)"}, {"For guests", "(1 without a label)"}} {
		if _, err := pool.Exec(ctx, `UPDATE invite_codes SET label = $1`, step.label); err != nil {
			t.Fatal(err)
		}
		rec := do(t, h, http.MethodDelete, Prefix+"/admin/access-groups/"+group, "", remove)
		problem := requireProblem(t, rec, TypeConflict)
		if !strings.Contains(problem.Detail, step.want) || strings.Contains(strings.ToUpper(rec.Body.String()), "GUESTS") {
			t.Fatalf("delete refusal = %s, want %s and never the code", rec.Body, step.want)
		}
	}
}
