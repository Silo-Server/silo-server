package main

import (
	"strings"
	"testing"
)

func TestParseAuthCommand(t *testing.T) {
	for args, want := range map[string]authCommand{
		"local-login enable":                             {envFile: ".env"},
		"local-login enable -user a -temporary-password": {envFile: ".env", user: "a", temporaryPassword: true},
		"second-factor reset -user a@example.test":       {envFile: ".env", user: "a@example.test", resetSecondFactor: true},
		"second-factor reset -env x -user a":             {envFile: "x", user: "a", resetSecondFactor: true},
	} {
		if got, err := parseAuthCommand(strings.Fields(args)); err != nil || got != want {
			t.Errorf("%s = %+v, %v", args, got, err)
		}
	}
	// A reset always names one account.
	for _, args := range []string{"", "second-factor", "second-factor reset", "second-factor reset -user", "second-factor enable -user a",
		"second-factor reset -user a extra", "second-factor reset -user a -temporary-password", "local-login reset -user a"} {
		if got, err := parseAuthCommand(strings.Fields(args)); err == nil {
			t.Errorf("%q = %+v, want the usage", args, got)
		}
	}
	if _, err := parseAuthCommand([]string{"second-factor", "reset", "-user", " "}); err == nil {
		t.Error("a blank account was accepted")
	}
}
