package icloud

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func withMockOPRunner(t *testing.T, fn opRunner) {
	t.Helper()
	prev := runOPCommand
	runOPCommand = fn
	t.Cleanup(func() { runOPCommand = prev })
}

func TestSearch1PasswordAppleItemsRanksExactMatchFirst(t *testing.T) {
	sample := `[
		{
			"id": "item-other",
			"title": "github.com",
			"category": "LOGIN",
			"vault": {"id": "v1", "name": "Personal"},
			"additional_information": "alice@me.com",
			"urls": [{"href": "https://github.com"}]
		},
		{
			"id": "item-family",
			"title": "icloud.com",
			"category": "LOGIN",
			"vault": {"id": "v1", "name": "Personal"},
			"additional_information": "bob@icloud.com",
			"urls": [{"href": "https://www.icloud.com"}]
		},
		{
			"id": "item-note",
			"title": "Apple Recovery Key",
			"category": "SECURE_NOTE",
			"vault": {"id": "v1", "name": "Personal"}
		},
		{
			"id": "item-exact",
			"title": "icloud.com",
			"category": "LOGIN",
			"vault": {"id": "v1", "name": "Personal"},
			"additional_information": "alice@me.com",
			"urls": [{"href": "https://www.icloud.com"}]
		}
	]`

	withMockOPRunner(t, func(_ context.Context, args ...string) (string, string, error) {
		if len(args) >= 2 && args[0] == "item" && args[1] == "list" {
			return sample, "", nil
		}
		return "", "", errors.New("unexpected args")
	})

	items, err := Search1PasswordAppleItems(context.Background(), "alice@me.com")
	if err != nil {
		t.Fatalf("Search1PasswordAppleItems failed: %v", err)
	}
	if len(items) != 2 {
		t.Fatalf("expected 2 Apple/iCloud LOGIN items, got %d: %+v", len(items), items)
	}
	if items[0].ID != "item-exact" {
		t.Fatalf("expected exact Apple ID match first, got %+v", items[0])
	}
	if items[1].ID != "item-family" {
		t.Fatalf("expected second icloud item, got %+v", items[1])
	}
}

func TestResolve1PasswordPasswordRefUsesItemID(t *testing.T) {
	itemJSON := `{
		"fields": [
			{"id": "username", "label": "username", "type": "STRING"},
			{"id": "password", "label": "password", "type": "CONCEALED"}
		]
	}`
	withMockOPRunner(t, func(_ context.Context, args ...string) (string, string, error) {
		if len(args) >= 3 && args[0] == "item" && args[1] == "get" && args[2] == "item-abc123example" {
			return itemJSON, "", nil
		}
		return "", "", errors.New("unexpected args")
	})

	ref, err := Resolve1PasswordPasswordRef(context.Background(), OnePasswordItem{
		ID:        "item-abc123example",
		Title:     "icloud.com",
		VaultID:   "vault-xyz789example",
		VaultName: "Personal",
	})
	if err != nil {
		t.Fatalf("Resolve1PasswordPasswordRef failed: %v", err)
	}
	if ref != "op://Personal/item-abc123example/password" {
		t.Fatalf("unexpected secret ref: %q", ref)
	}
}

func TestBuild1PasswordSecretRefFallsBackToVaultIDOnSlash(t *testing.T) {
	ref := Build1PasswordSecretRef("Work/Shared", "vault123", "item456", "password")
	if ref != "op://vault123/item456/password" {
		t.Fatalf("unexpected ref: %q", ref)
	}
}

func TestDiagnose1PasswordError(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"[ERROR] no account found for filter", "Integrate with 1Password CLI"},
		{"more than one item matches icloud.com", "unique ID"},
		{"\"Apple ID\" isn't an item in the \"Personal\" vault", "couldn't find"},
		{"timed out waiting for 1Password CLI authorization", "canceled or timed out"},
	}
	for _, tc := range cases {
		got := Diagnose1PasswordError(errors.New(tc.in))
		if !strings.Contains(got, tc.want) {
			t.Errorf("Diagnose1PasswordError(%q) = %q, want substring %q", tc.in, got, tc.want)
		}
	}
}
