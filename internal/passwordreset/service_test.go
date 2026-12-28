package passwordreset

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/mail"
	"github.com/Silo-Server/silo-server/internal/models"
)

type fakeRepo struct {
	issued    []string
	completed []string
	user      *models.User
	// requested records IssueUnlessRecent calls; recent makes it find a
	// link younger than the cooldown.
	requested []requestedLink
	recent    bool
	withdrawn []string
}

type requestedLink struct {
	userID    int
	tokenHash string
	expiresAt time.Time
	minAge    time.Duration
}

func (f *fakeRepo) Issue(_ context.Context, _ int, _, tokenHash string, _ Issuer, _ time.Time, _ Delivery) error {
	f.issued = append(f.issued, tokenHash)
	return nil
}

func (f *fakeRepo) Withdraw(_ context.Context, _ int, tokenHash string) error {
	f.withdrawn = append(f.withdrawn, tokenHash)
	return nil
}

func (f *fakeRepo) IssueUnlessRecent(_ context.Context, userID int, _, tokenHash string, expiresAt time.Time, minAge time.Duration) (bool, error) {
	f.requested = append(f.requested, requestedLink{userID, tokenHash, expiresAt, minAge})
	return !f.recent, nil
}

func (f *fakeRepo) Lookup(context.Context, string) (*Link, error) { return nil, ErrNotFound }

func (f *fakeRepo) Complete(_ context.Context, tokenHash, _ string) (*models.User, error) {
	f.completed = append(f.completed, tokenHash)
	return f.user, nil
}

type fakeUsers map[int]*models.User

func (f fakeUsers) GetByID(_ context.Context, id int) (*models.User, error) {
	if u, ok := f[id]; ok {
		return u, nil
	}
	return nil, auth.ErrNotFound
}

func (f fakeUsers) GetByUsername(_ context.Context, username string) (*models.User, error) {
	for _, u := range f {
		if u.Username == username {
			return u, nil
		}
	}
	return nil, auth.ErrNotFound
}

func (f fakeUsers) GetByEmail(_ context.Context, email string) (*models.User, error) {
	for _, u := range f {
		if u.Email != "" && u.Email == email {
			return u, nil
		}
	}
	return nil, auth.ErrNotFound
}

type fakeMail struct {
	enabled bool
	err     error
	sent    []mail.Message
}

func (f *fakeMail) Enabled(context.Context) bool { return f.enabled }
func (f *fakeMail) Send(_ context.Context, msg mail.Message) error {
	f.sent = append(f.sent, msg)
	return f.err
}

type fakeSettings map[string]string

func (f fakeSettings) Get(_ context.Context, key string) (string, error) { return f[key], nil }

type fakeSessions struct {
	err error
	// userID is the account sign-in resolves to; 0 means 5.
	userID    int
	loggedOut *[]string
}

func (f fakeSessions) Login(context.Context, string, string, string, string) (*auth.TokenPair, *models.User, error) {
	if f.err != nil {
		return nil, nil, f.err
	}
	id := f.userID
	if id == 0 {
		id = 5
	}
	return &auth.TokenPair{AccessToken: "access", SessionID: "sess"}, &models.User{ID: id}, nil
}

func (f fakeSessions) Logout(_ context.Context, sessionID string) error {
	if f.loggedOut != nil {
		*f.loggedOut = append(*f.loggedOut, sessionID)
	}
	return nil
}

func newTestService(repo *fakeRepo, sender *fakeMail, settings fakeSettings) *Service {
	users := fakeUsers{
		5: {ID: 5, Username: "alice", Email: "alice@example.test", PasswordHash: "hash", LocalPasswordLoginEnabled: true, Enabled: true},
		6: {ID: 6, Username: "sso", Email: "sso@example.test", PasswordHash: "hash", Enabled: true},
		7: {ID: 7, Username: "off", Email: "off@example.test", PasswordHash: "hash", LocalPasswordLoginEnabled: true},
		8: {ID: 8, Username: "nomail", PasswordHash: "hash", LocalPasswordLoginEnabled: true, Enabled: true},
	}
	s := &Service{repo: repo, users: users, sessions: fakeSessions{}, mail: sender, settings: settings, ttl: DefaultTTL, now: time.Now,
		pending: make(chan struct{}, maxPendingRequests), async: func(fn func()) { fn() }}
	return s
}

// selfServiceSettings turns self-service reset on for a server with a public URL.
func selfServiceSettings() fakeSettings {
	return fakeSettings{"server.public_url": "https://silo.example.test", SettingSelfService: "true"}
}

func TestRequestIsSilentWhenNothingShouldBeSent(t *testing.T) {
	for name, login := range map[string]string{
		"unknown account":   "ghost",
		"unknown address":   "ghost@example.test",
		"external provider": "sso",
		"disabled":          "off",
		"no email":          "nomail",
	} {
		repo, sender := &fakeRepo{}, &fakeMail{enabled: true}
		s := newTestService(repo, sender, selfServiceSettings())
		if err := s.Request(t.Context(), login); err != nil {
			t.Errorf("%s: answered differently: %v", name, err)
		}
		if len(repo.requested) != 0 || len(sender.sent) != 0 {
			t.Errorf("%s: stored %d links, sent %d emails", name, len(repo.requested), len(sender.sent))
		}
	}

	// A link sent moments ago is neither replaced nor sent again.
	repo, sender := &fakeRepo{recent: true}, &fakeMail{enabled: true}
	s := newTestService(repo, sender, selfServiceSettings())
	if err := s.Request(t.Context(), "alice"); err != nil || len(repo.requested) != 1 || len(sender.sent) != 0 {
		t.Fatalf("cooldown: %v, stored %d, sent %d", err, len(repo.requested), len(sender.sent))
	}
}

// "Forgot password?" follows the same rule as an administrator's link: no
// email carries an address only some people can open.
func TestRequestFollowsPublicURLReach(t *testing.T) {
	const private = "http://192.168.1.20:8080"
	for name, tc := range map[string]struct {
		publicURL, confirmed string
		sent                 int
	}{
		"this machine":      {"http://localhost:8080", "", 0},
		"private":           {private, "", 0},
		"private confirmed": {private, private, 1},
	} {
		repo, sender := &fakeRepo{}, &fakeMail{enabled: true}
		settings := selfServiceSettings()
		settings["server.public_url"] = tc.publicURL
		settings["server.public_url_private_confirmed"] = tc.confirmed
		s := newTestService(repo, sender, settings)
		err := s.Request(t.Context(), "alice")
		if refused := errors.Is(err, ErrSelfServiceNotConfigured); refused != (tc.sent == 0) || len(sender.sent) != tc.sent {
			t.Errorf("%s: err = %v, sent %d emails, want %d", name, err, len(sender.sent), tc.sent)
		}
	}
}

func TestIssueRefusesBeforeMinting(t *testing.T) {
	repo := &fakeRepo{}
	s := newTestService(repo, &fakeMail{}, fakeSettings{"server.public_url": "https://silo.example.test"})
	for name, tc := range map[string]struct {
		in   IssueInput
		want error
	}{
		"external provider": {IssueInput{UserID: 6, Delivery: DeliveryLink}, auth.ErrPasswordLoginDisabled},
		"disabled":          {IssueInput{UserID: 7, Delivery: DeliveryLink}, ErrAccountDisabled},
		"unknown account":   {IssueInput{UserID: 99, Delivery: DeliveryLink}, auth.ErrNotFound},
	} {
		if _, err := s.Issue(t.Context(), tc.in); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", name, err, tc.want)
		}
	}
	if len(repo.issued) != 0 {
		t.Fatalf("a refused request replaced the account's link %d times", len(repo.issued))
	}
}

func TestCompleteValidatesFirstAndReportsCommittedReset(t *testing.T) {
	repo := &fakeRepo{user: &models.User{ID: 5, Username: "alice"}}
	s := newTestService(repo, &fakeMail{}, fakeSettings{})
	var revoked []int
	s.OnSessionsRevoked(func(_ context.Context, id int) { revoked = append(revoked, id) })

	if _, _, err := s.Complete(t.Context(), "tok", "short", "", ""); !errors.Is(err, auth.ErrPasswordTooShort) || len(repo.completed) != 0 {
		t.Fatalf("short password: %v, spent %d links", err, len(repo.completed))
	}
	if _, _, err := s.Complete(t.Context(), " ", "long-enough", "", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("blank token: %v", err)
	}
	pair, _, err := s.Complete(t.Context(), "tok", "long-enough", "", "")
	if err != nil || pair == nil || len(revoked) != 1 || revoked[0] != 5 {
		t.Fatalf("complete = %v, revoked %v", err, revoked)
	}

	s.sessions = fakeSessions{err: errors.New("login down")}
	pair, user, err := s.Complete(t.Context(), "tok", "long-enough", "", "")
	if !errors.Is(err, ErrSessionStart) || pair != nil || user == nil {
		t.Fatalf("sign-in failure after commit = %v, %v, %v", pair, user, err)
	}

	// Sign-in that resolves to a different account returns no session and
	// revokes the one it created.
	var loggedOut []string
	s.sessions = fakeSessions{userID: 6, loggedOut: &loggedOut}
	pair, user, err = s.Complete(t.Context(), "tok", "long-enough", "", "")
	if !errors.Is(err, ErrSessionStart) || pair != nil || user == nil || user.ID != 5 || len(loggedOut) != 1 {
		t.Fatalf("sign-in as another account = %v, %v, %v, revoked %v", pair, user, err, loggedOut)
	}
}
