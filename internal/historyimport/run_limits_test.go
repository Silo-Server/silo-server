package historyimport

import "testing"

// limitsRepository is the personal-run schema plus one movie and one episode
// of a series in the catalog.
func limitsRepository(t *testing.T) *Repository {
	t.Helper()
	repo := personalEffectRepository(t)
	makeUserOneAdmin(t, repo)
	if _, err := repo.pool.Exec(t.Context(), `INSERT INTO media_items VALUES('series','series','Show',2020,'matched',NULL,NULL,'9000');
 INSERT INTO media_item_libraries VALUES ('series');
 CREATE TABLE episodes(content_id text PRIMARY KEY,series_id text,title text,season_number integer,episode_number integer,imdb_id text,tmdb_id text,tvdb_id text,
   provider_season_number integer,provider_episode_number integer,unlisted boolean NOT NULL DEFAULT false);
 INSERT INTO episodes (content_id,series_id,title,season_number,episode_number) VALUES('episode','series','Pilot',1,1)`); err != nil {
		t.Fatal(err)
	}
	return repo
}

func limitsHistory(t *testing.T, repo *Repository) []string {
	t.Helper()
	rows, err := repo.pool.Query(t.Context(), `SELECT media_item_id||'@'||to_char(watched_at AT TIME ZONE 'UTC','YYYY-MM-DD') FROM user_watch_history WHERE user_id=1 AND profile_id='p' ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var history []string
	for rows.Next() {
		var entry string
		if err := rows.Scan(&entry); err != nil {
			t.Fatal(err)
		}
		history = append(history, entry)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return history
}
