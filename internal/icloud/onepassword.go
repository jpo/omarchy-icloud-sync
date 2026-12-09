package icloud

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/jpo/omarchy-icloud-sync/internal/models"
)

const opCommandTimeout = 60 * time.Second

// OnePasswordItem holds non-secret metadata for a 1Password item returned by `op item list`.
type OnePasswordItem struct {
	ID        string
	Title     string
	Category  string
	VaultID   string
	VaultName string
	Username  string
	URLs      []string
}

type opRunner func(ctx context.Context, args ...string) (stdout string, stderr string, err error)

var runOPCommand opRunner = defaultRunOPCommand

func defaultRunOPCommand(ctx context.Context, args ...string) (string, string, error) {
	opBin, err := exec.LookPath("op")
	if err != nil {
		return "", "", fmt.Errorf("%w: 1Password CLI ('op') not found on PATH; install 1Password CLI or use --prompt-password", models.ErrICloudSync)
	}
	cmdCtx, cancel := context.WithTimeout(ctx, opCommandTimeout)
	defer cancel()

	cmd := exec.CommandContext(cmdCtx, opBin, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if errors.Is(cmdCtx.Err(), context.DeadlineExceeded) {
			return "", "", fmt.Errorf("%w: timed out waiting for 1Password CLI authorization", models.ErrICloudSync)
		}
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg == "" {
			errMsg = err.Error()
		}
		return stdout.String(), errMsg, fmt.Errorf("%w: %s", models.ErrICloudSync, errMsg)
	}
	return stdout.String(), strings.TrimSpace(stderr.String()), nil
}

// Is1PasswordAvailable returns true if the 1Password CLI (`op`) is installed on PATH.
func Is1PasswordAvailable() bool {
	_, err := exec.LookPath("op")
	return err == nil
}

func validatePasswordRef(ref string) error {
	if !strings.HasPrefix(ref, "op://") {
		return fmt.Errorf("%w: password_ref must be a 1Password secret reference starting with 'op://'", models.ErrICloudSync)
	}
	for _, r := range ref {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("%w: password_ref contains invalid control characters", models.ErrICloudSync)
		}
	}
	return nil
}

// ReadPasswordFrom1Password fetches the Apple ID password on-demand via `op read <op://...>`.
func ReadPasswordFrom1Password(ctx context.Context, passwordRef string) (string, error) {
	ref := strings.TrimSpace(passwordRef)
	if err := validatePasswordRef(ref); err != nil {
		return "", err
	}
	stdout, _, err := runOPCommand(ctx, "read", "--no-newline", "--", ref)
	if err != nil {
		return "", fmt.Errorf("%w: 1Password CLI failed to read %q: %v", models.ErrICloudSync, ref, err)
	}
	password := strings.TrimRight(stdout, "\r\n")
	if password == "" {
		return "", fmt.Errorf("%w: 1Password secret at %q was empty", models.ErrICloudSync, ref)
	}
	return password, nil
}

// Test1PasswordSecretRef verifies that a 1Password secret reference resolves to a non-empty value
// without exposing the secret itself.
func Test1PasswordSecretRef(ctx context.Context, passwordRef string) error {
	_, err := ReadPasswordFrom1Password(ctx, passwordRef)
	return err
}

// Diagnose1PasswordError translates raw `op` CLI failures into plain-English guidance.
func Diagnose1PasswordError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	low := strings.ToLower(msg)

	switch {
	case strings.Contains(low, "not found on path"):
		return "1Password CLI ('op') is not installed. You can type your Apple ID password directly instead."
	case strings.Contains(low, "no account found") ||
		strings.Contains(low, "not signed in") ||
		strings.Contains(low, "no accounts configured") ||
		strings.Contains(low, "sign in to an account") ||
		strings.Contains(low, "cannot connect to 1password app"):
		return "1Password CLI isn't connected to the 1Password app yet.\nOpen 1Password -> Settings -> Developer and turn on \"Integrate with 1Password CLI\", then try again."
	case strings.Contains(low, "more than one item") || strings.Contains(low, "multiple items"):
		return "Multiple 1Password items share that name. Run 'icloud-sync setup' to pick the exact Apple ID item by its unique ID."
	case strings.Contains(low, "isn't an item") ||
		strings.Contains(low, "could not find") ||
		strings.Contains(low, "not found") ||
		strings.Contains(low, "isn't a vault"):
		return "1Password couldn't find that vault, item, or field. Run 'icloud-sync setup' to pick your Apple ID item automatically."
	case strings.Contains(low, "timed out") ||
		strings.Contains(low, "authorization") ||
		strings.Contains(low, "canceled") ||
		strings.Contains(low, "cancelled") ||
		strings.Contains(low, "denied"):
		return "1Password authorization was canceled or timed out. Unlock 1Password and try again."
	default:
		return msg
	}
}

func isSafeOPSegment(s string) bool {
	if s == "" || strings.TrimSpace(s) != s {
		return false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f || r == '/' || r == '\\' {
			return false
		}
	}
	return true
}

// Build1PasswordSecretRef constructs an unambiguous op:// reference using the item's unique ID
// so multiple items with the same title (e.g. several "icloud.com" logins) never collide.
func Build1PasswordSecretRef(vaultName, vaultID, itemID, fieldID string) string {
	vaultSeg := strings.TrimSpace(vaultID)
	if isSafeOPSegment(vaultName) {
		vaultSeg = vaultName
	}
	itemSeg := strings.TrimSpace(itemID)
	fieldSeg := strings.TrimSpace(fieldID)
	if !isSafeOPSegment(fieldSeg) {
		fieldSeg = "password"
	}
	if !isSafeOPSegment(vaultSeg) || !isSafeOPSegment(itemSeg) {
		return ""
	}
	return fmt.Sprintf("op://%s/%s/%s", vaultSeg, itemSeg, fieldSeg)
}

type opListEntry struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Category string `json:"category"`
	Vault    struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"vault"`
	AdditionalInfo string `json:"additional_information"`
	URLs           []struct {
		Href string `json:"href"`
	} `json:"urls"`
}

func isAppleOrICloudItem(it OnePasswordItem) bool {
	lowTitle := strings.ToLower(it.Title)
	if strings.Contains(lowTitle, "icloud") || strings.Contains(lowTitle, "apple") {
		return true
	}
	for _, u := range it.URLs {
		lu := strings.ToLower(u)
		if strings.Contains(lu, "icloud.com") || strings.Contains(lu, "apple.com") {
			return true
		}
	}
	return false
}

func scoreAppleItem(it OnePasswordItem, appleID string) int {
	score := 0
	normApple := strings.ToLower(strings.TrimSpace(appleID))
	normUser := strings.ToLower(strings.TrimSpace(it.Username))
	if normApple != "" && normUser == normApple {
		score += 100
	}
	lowTitle := strings.ToLower(it.Title)
	if strings.Contains(lowTitle, "icloud") || strings.Contains(lowTitle, "apple id") || strings.Contains(lowTitle, "apple account") {
		score += 50
	} else if strings.Contains(lowTitle, "apple") {
		score += 30
	}
	for _, u := range it.URLs {
		lu := strings.ToLower(u)
		if strings.Contains(lu, "icloud.com") || strings.Contains(lu, "appleid.apple.com") || strings.Contains(lu, "account.apple.com") {
			score += 25
			break
		}
	}
	return score
}

// Search1PasswordAppleItems queries `op item list --format json` (metadata only; never reads secrets)
// and returns Apple / iCloud login items ranked best-first for appleID.
func Search1PasswordAppleItems(ctx context.Context, appleID string) ([]OnePasswordItem, error) {
	stdout, _, err := runOPCommand(ctx, "item", "list", "--format", "json")
	if err != nil {
		return nil, err
	}
	trimmed := strings.TrimSpace(stdout)
	if trimmed == "" {
		return []OnePasswordItem{}, nil
	}
	var entries []opListEntry
	if err := json.Unmarshal([]byte(trimmed), &entries); err != nil {
		return nil, fmt.Errorf("failed to parse 1Password item list: %w", err)
	}

	candidates := make([]OnePasswordItem, 0)
	for _, e := range entries {
		cat := strings.ToUpper(strings.TrimSpace(e.Category))
		if cat != "" && cat != "LOGIN" {
			continue
		}
		urls := make([]string, 0, len(e.URLs))
		for _, u := range e.URLs {
			if strings.TrimSpace(u.Href) != "" {
				urls = append(urls, strings.TrimSpace(u.Href))
			}
		}
		it := OnePasswordItem{
			ID:        strings.TrimSpace(e.ID),
			Title:     strings.TrimSpace(e.Title),
			Category:  cat,
			VaultID:   strings.TrimSpace(e.Vault.ID),
			VaultName: strings.TrimSpace(e.Vault.Name),
			Username:  strings.TrimSpace(e.AdditionalInfo),
			URLs:      urls,
		}
		if it.ID == "" || (it.VaultID == "" && it.VaultName == "") {
			continue
		}
		if isAppleOrICloudItem(it) {
			candidates = append(candidates, it)
		}
	}

	sort.SliceStable(candidates, func(i, j int) bool {
		si := scoreAppleItem(candidates[i], appleID)
		sj := scoreAppleItem(candidates[j], appleID)
		if si != sj {
			return si > sj
		}
		ti := strings.ToLower(candidates[i].Title)
		tj := strings.ToLower(candidates[j].Title)
		if ti != tj {
			return ti < tj
		}
		return candidates[i].ID < candidates[j].ID
	})

	return candidates, nil
}

// Resolve1PasswordPasswordRef inspects a chosen item's field metadata (never reading or logging values)
// and returns an unambiguous ID-based op:// secret reference to its password field.
func Resolve1PasswordPasswordRef(ctx context.Context, item OnePasswordItem) (string, error) {
	if strings.TrimSpace(item.ID) == "" {
		return "", errors.New("1Password item ID is empty")
	}
	args := []string{"item", "get", item.ID, "--format", "json"}
	if strings.TrimSpace(item.VaultID) != "" {
		args = append(args, "--vault", item.VaultID)
	} else if strings.TrimSpace(item.VaultName) != "" {
		args = append(args, "--vault", item.VaultName)
	}

	stdout, _, err := runOPCommand(ctx, args...)
	if err != nil {
		return "", err
	}

	var parsed struct {
		Fields []struct {
			ID    string `json:"id"`
			Label string `json:"label"`
			Type  string `json:"type"`
		} `json:"fields"`
	}
	if err := json.Unmarshal([]byte(stdout), &parsed); err != nil {
		return "", fmt.Errorf("failed to parse 1Password item metadata: %w", err)
	}

	fieldID := ""
	firstConcealed := ""
	for _, f := range parsed.Fields {
		id := strings.TrimSpace(f.ID)
		label := strings.ToLower(strings.TrimSpace(f.Label))
		typ := strings.ToUpper(strings.TrimSpace(f.Type))
		if id == "password" {
			fieldID = id
			break
		}
		if typ == "CONCEALED" && label == "password" && id != "" {
			fieldID = id
		}
		if typ == "CONCEALED" && firstConcealed == "" && id != "" {
			firstConcealed = id
		}
	}
	if fieldID == "" {
		if firstConcealed != "" {
			fieldID = firstConcealed
		} else {
			fieldID = "password"
		}
	}

	ref := Build1PasswordSecretRef(item.VaultName, item.VaultID, item.ID, fieldID)
	if ref == "" {
		return "", errors.New("could not construct valid 1Password secret reference for item")
	}
	return ref, nil
}
