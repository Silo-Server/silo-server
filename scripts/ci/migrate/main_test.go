package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestInvalidDatabaseURLDoesNotDiscloseCredentials(t *testing.T) {
	t.Setenv("DATABASE_URL_FILE", "")
	t.Setenv("DATABASE_URL", "postgres://test-user:test-password@localhost:invalid/db")
	var output bytes.Buffer
	err := run(t.Context(), []string{"--env="}, &output)
	if err == nil || !strings.Contains(err.Error(), "database pool") {
		t.Fatalf("run = %v; want database pool error", err)
	}
	if strings.Contains(err.Error()+output.String(), "test-password") {
		t.Fatal("invalid URL error disclosed the password")
	}
}
