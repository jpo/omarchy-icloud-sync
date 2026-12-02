package notify

import (
	"context"
	"log/slog"
	"os/exec"
	"strings"
	"sync"
	"time"
)

type Urgency string

const (
	UrgencyLow      Urgency = "low"
	UrgencyNormal   Urgency = "normal"
	UrgencyCritical Urgency = "critical"
)

// Notifier sends rate-limited desktop notifications via notify-send (non-fatal if unavailable).
type Notifier struct {
	AppName     string
	MinInterval time.Duration

	mu       sync.Mutex
	lastSent map[string]time.Time
}

// New creates a Notifier with the given minimum interval per category key.
func New(appName string, minInterval time.Duration) *Notifier {
	if appName == "" {
		appName = "icloud-sync"
	}
	return &Notifier{
		AppName:     appName,
		MinInterval: minInterval,
		lastSent:    make(map[string]time.Time),
	}
}

// sanitizeNotificationText strips control characters, escapes Pango/XML markup, and bounds length.
func sanitizeNotificationText(s string, maxRunes int) string {
	var b strings.Builder
	b.Grow(len(s))
	count := 0
	for _, r := range s {
		if maxRunes > 0 && count >= maxRunes {
			b.WriteString("...")
			break
		}
		if r < 0x20 || r == 0x7f {
			b.WriteByte(' ')
			count++
			continue
		}
		switch r {
		case '&':
			b.WriteString("&amp;")
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		default:
			b.WriteRune(r)
		}
		count++
	}
	return strings.TrimSpace(b.String())
}

// Send dispatches a desktop notification unless rate-limited or notify-send is unavailable.
func (n *Notifier) Send(title, body string, urgency Urgency, categoryKey string) bool {
	if urgency == "" {
		urgency = UrgencyNormal
	}
	if categoryKey != "" && n.MinInterval > 0 {
		n.mu.Lock()
		now := time.Now()
		if last, ok := n.lastSent[categoryKey]; ok && now.Sub(last) < n.MinInterval {
			n.mu.Unlock()
			return false
		}
		n.lastSent[categoryKey] = now
		n.mu.Unlock()
	}

	binary, err := exec.LookPath("notify-send")
	if err != nil {
		slog.Debug("notify-send not found; skipping notification", "title", title)
		return false
	}

	safeTitle := sanitizeNotificationText(title, 200)
	safeBody := sanitizeNotificationText(body, 512)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary,
		"--app-name", n.AppName,
		"--urgency", string(urgency),
		"--",
		safeTitle,
		safeBody,
	)
	if err := cmd.Run(); err != nil {
		slog.Debug("failed to send desktop notification", "err", err)
		return false
	}
	return true
}
