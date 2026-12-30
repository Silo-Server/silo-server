package apiv2

import (
	"context"
	"errors"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/clientip"
)

// The server's own sign-in page for apps (docs/auth-api.md, "Signing an app
// in on the server's page"): what the web page at /login/app calls.

// appSignInDomain names the page in its problems.
const appSignInDomain = "app sign-in"

// AppSignInService is the slice of *auth.AppSignIns the page's operations use.
type AppSignInService interface {
	// Available reports whether the page can work at all; Offered whether
	// provider discovery lists it.
	Available(ctx context.Context) (bool, error)
	Offered(ctx context.Context) (bool, error)
	Page(ctx context.Context, flow auth.AppSignInFlow) (auth.AppSignInPage, error)
	Password(ctx context.Context, flow auth.AppSignInFlow, username, password, deviceName, ip string) (string, error)
	SecondFactor(ctx context.Context, flow auth.AppSignInFlow, in auth.SecondFactorSignIn) (string, error)
	Continue(ctx context.Context, flow auth.AppSignInFlow, claims *auth.Claims, answer *auth.SecondFactorAnswer, deviceName, ip string) (string, error)
	Cancel(ctx context.Context, flow auth.AppSignInFlow) (string, error)
}

// AppSignInFlowParam names the open page.
type AppSignInFlowParam struct {
	Flow string `path:"flow" minLength:"1" maxLength:"128" doc:"The flow of the page's address. It works only in the browser that holds the flow's cookie, which the start set" example:"3f2b47eb7b36dd2d"`
}

func (p AppSignInFlowParam) domain(ctx context.Context) auth.AppSignInFlow {
	flow := auth.AppSignInFlow{ID: p.Flow}
	if r := requestFrom(ctx); r != nil {
		if cookie, err := r.Cookie(auth.AppSignInCookieName(p.Flow)); err == nil {
			flow.Binder = cookie.Value
		}
	}
	return flow
}

// AppSignIn is an open sign-in page.
type AppSignIn struct {
	ServerName    string  `json:"server_name" doc:"This server's name, for the page to show" example:"Silo"`
	ChooseAccount bool    `json:"choose_account" doc:"The app asked for another account (prompt=select_account): do not offer the account this browser is signed in with first" example:"false"`
	ExpiresAt     Instant `json:"expires_at" doc:"When the page stops working"`
}

// AppSignInOutput answers getAppSignIn.
type AppSignInOutput struct {
	Body AppSignIn
}

// AppSignInRedirect is where the browser goes to return to the app.
type AppSignInRedirect struct {
	RedirectURL string `json:"redirect_url" format:"uri" doc:"The app's redirect address (see startNativeOAuthLogin); navigate the same browser there at once. A code in it is valid for 60 seconds" example:"org.siloserver.silo:/auth/callback?code=3f2b47eb7b36dd2d&iss=https%3A%2F%2Fsilo.example.test&server=5f6b&state=Zm9v"`
}

// AppSignInRedirectOutput answers the operations that end the page.
type AppSignInRedirectOutput struct {
	Body AppSignInRedirect
}

// AppSignInPasswordInput is the page's password form.
type AppSignInPasswordInput struct {
	AppSignInFlowParam
	RawBody []byte
	Body    struct {
		Username string `json:"username" minLength:"1" maxLength:"320" doc:"Username or email address" example:"alice"`
		Password string `json:"password" minLength:"1" maxLength:"1024" doc:"Silo or directory password" example:"correct horse battery staple"`
	}
}

// AppSignInSecondFactorInput answers the password's challenge.
type AppSignInSecondFactorInput struct {
	AppSignInFlowParam
	RawBody []byte
	Body    struct {
		Challenge string `json:"challenge" minLength:"1" maxLength:"128" doc:"The challenge of signInAppWithPassword's second_factor_required problem" example:"Zm9yIGRvY3VtZW50YXRpb24gb25seSwgbm90IGEga2V5"`
		SecondFactorAnswer
	}
}

// ContinueAppSignInInput confirms the account the browser is signed in to.
type ContinueAppSignInInput struct {
	AppSignInFlowParam
	RawBody []byte
	Body    struct {
		SecondFactor *SecondFactorAnswer `json:"second_factor,omitempty" doc:"A code from the authenticator app or a recovery code. Left out for an account with two-step sign-in, the answer is 403 second_factor_required with the methods it has"`
	}
}

// AppSignInFlowInput names the open page and nothing else.
type AppSignInFlowInput struct {
	AppSignInFlowParam
}

const appSignInRule = " The page works only in the browser that opened it: an unknown, used or expired flow, or one without its cookie, is 404 not_found, and the person starts again in the app. Cross-site requests are refused. No session is opened and no token is answered here: the app's session opens when it redeems the code with completeOAuthLogin, which checks the account again."

func registerAppSignIn(reg *Registry) {
	page := humaOp(http.MethodGet, Prefix+"/auth/app-sign-in/{flow}", "getAppSignIn", oauthTag,
		"Describe the open sign-in page of an app.")
	page.Description = "startAppSignIn sends the system browser to /login/app?flow=, and that page calls this." + appSignInRule
	page.Errors = []int{http.StatusNotFound}
	Register(reg, Operation{Operation: page, Class: ClassPublic, ServiceBacked: true, SameOrigin: true}, reg.getAppSignIn)

	step := func(path, id, summary, description string) Operation {
		op := humaOp(http.MethodPost, Prefix+"/auth/app-sign-in/{flow}/"+path, id, oauthTag, summary)
		op.Description = description + appSignInRule
		op.Errors = []int{http.StatusForbidden, http.StatusNotFound}
		return Operation{Operation: op, RetrySafety: RetrySafetyNonRetryable, Class: ClassPublic, ServiceBacked: true, SameOrigin: true, RateLimitBucket: loginDomain}
	}
	password := step("password", "signInAppWithPassword", "Sign an app in with a password on the server's page.",
		"Checks a Silo or directory password by login's rules and with its refusals and budgets. An account with two-step sign-in is 403 second_factor_required with a challenge for completeAppSignInSecondFactor, or 403 second_factor_unavailable when nothing can answer it; that challenge does not work with completeLoginSecondFactor.")
	password.Errors = append(password.Errors, http.StatusUnauthorized, http.StatusConflict, http.StatusTooManyRequests)
	Register(reg, password, reg.signInAppWithPassword)

	second := step("second-factor", "completeAppSignInSecondFactor", "Finish an app's password sign-in with its second step.",
		"Answers signInAppWithPassword's challenge by the rules of completeLoginSecondFactor: a wrong code is 422 at body.code, a challenge that no longer works 401 challenge_invalid (enter the password again), too many wrong codes 429 rate_limited.")
	second.Errors = append(second.Errors, http.StatusUnauthorized, http.StatusConflict, http.StatusTooManyRequests)
	second.Audited = true
	Register(reg, second, reg.completeAppSignInSecondFactor)

	proceed := step("continue", "continueAppSignIn", "Sign an app in to the account this browser is signed in to.",
		"The person confirms the account on the page. An account with two-step sign-in needs a new code each time, whatever the browser's session proved. A session that was not opened with a password or through a sign-in provider, one from before this record was kept, an API key and an administrator acting as the account are 403 permission_denied: the page then asks for the password.")
	proceed.Errors = append(proceed.Errors, http.StatusConflict, http.StatusTooManyRequests)
	proceed.Class = ClassAuthenticated
	proceed.Audited = true
	proceed.DemoRestricted = true
	proceed.Origins = grantedRefusedSignIn
	Register(reg, proceed, reg.continueAppSignIn)

	// Out of sign-in budget, a person can still go back to the app.
	stop := step("cancel", "cancelAppSignIn", "Stop an app's sign-in and return to the app.",
		"The redirect carries error=canceled. Spends no sign-in budget.")
	stop.RateLimitBucket = ""
	Register(reg, stop, reg.cancelAppSignIn)
}

func (reg *Registry) getAppSignIn(ctx context.Context, in *AppSignInFlowInput) (*AppSignInOutput, error) {
	if reg.deps.AppSignIns == nil {
		return nil, unavailable(appSignInDomain)
	}
	page, err := reg.deps.AppSignIns.Page(ctx, in.domain(ctx))
	if err != nil {
		return nil, appSignInProblem(ctx, err, "")
	}
	return &AppSignInOutput{Body: AppSignIn{ServerName: page.ServerName, ChooseAccount: page.ChooseAccount, ExpiresAt: NewInstant(page.ExpiresAt)}}, nil
}

func (reg *Registry) signInAppWithPassword(ctx context.Context, in *AppSignInPasswordInput) (*AppSignInRedirectOutput, error) {
	if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
		return nil, p
	}
	if reg.deps.AppSignIns == nil {
		return nil, unavailable(appSignInDomain)
	}
	redirect, err := reg.deps.AppSignIns.Password(ctx, in.domain(ctx), in.Body.Username, in.Body.Password, userAgentOf(ctx), clientip.FromContext(ctx))
	return appSignInRedirect(ctx, redirect, err, "")
}

func (reg *Registry) completeAppSignInSecondFactor(ctx context.Context, in *AppSignInSecondFactorInput) (*AppSignInRedirectOutput, error) {
	if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
		return nil, p
	}
	if reg.deps.AppSignIns == nil {
		return nil, unavailable(appSignInDomain)
	}
	redirect, err := reg.deps.AppSignIns.SecondFactor(ctx, in.domain(ctx), auth.SecondFactorSignIn{
		Challenge: in.Body.Challenge, Answer: *in.Body.domain(), DeviceName: userAgentOf(ctx), IP: clientip.FromContext(ctx),
	})
	return appSignInRedirect(ctx, redirect, err, "code")
}

func (reg *Registry) continueAppSignIn(ctx context.Context, in *ContinueAppSignInInput) (*AppSignInRedirectOutput, error) {
	if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
		return nil, p
	}
	if reg.deps.AppSignIns == nil {
		return nil, unavailable(appSignInDomain)
	}
	claims := claimsFrom(ctx)
	if claims == nil {
		return nil, NewProblem(TypeAuthenticationRequired, "Authentication is required.")
	}
	if !claims.IsOwnLoginSession() {
		return nil, appSignInSessionProblem()
	}
	redirect, err := reg.deps.AppSignIns.Continue(ctx, in.domain(ctx), claims, in.Body.SecondFactor.domain(), userAgentOf(ctx), clientip.FromContext(ctx))
	return appSignInRedirect(ctx, redirect, err, "second_factor.code")
}

func (reg *Registry) cancelAppSignIn(ctx context.Context, in *AppSignInFlowInput) (*AppSignInRedirectOutput, error) {
	if reg.deps.AppSignIns == nil {
		return nil, unavailable(appSignInDomain)
	}
	redirect, err := reg.deps.AppSignIns.Cancel(ctx, in.domain(ctx))
	return appSignInRedirect(ctx, redirect, err, "")
}

func userAgentOf(ctx context.Context) string {
	if r := requestFrom(ctx); r != nil {
		return r.UserAgent()
	}
	return ""
}

func appSignInRedirect(ctx context.Context, redirect string, err error, codeField string) (*AppSignInRedirectOutput, error) {
	if err != nil {
		return nil, appSignInProblem(ctx, err, codeField)
	}
	return &AppSignInRedirectOutput{Body: AppSignInRedirect{RedirectURL: redirect}}, nil
}

func appSignInSessionProblem() *Problem {
	return NewProblem(TypePermissionDenied, "This browser's session cannot sign an app in; sign in with a password instead.")
}

// appSignInProblem renders a failed step of the page: login's refusals, and
// the page's own.
func appSignInProblem(ctx context.Context, err error, codeField string) *Problem {
	switch {
	case errors.Is(err, auth.ErrAppSignInGone):
		return NewProblem(TypeNotFound, "This sign-in has expired or was already used; start it again in the app.")
	case errors.Is(err, auth.ErrAppSignInSession):
		return appSignInSessionProblem()
	}
	if p := secondFactorProblem(err, codeField); p != nil {
		return p
	}
	return loginProblem(handlers.PasswordSignInFailure(ctx, err))
}
