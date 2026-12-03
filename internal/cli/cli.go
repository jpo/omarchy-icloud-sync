package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/jpo/icloud-sync/internal/config"
	"github.com/jpo/icloud-sync/internal/daemon"
	"github.com/jpo/icloud-sync/internal/engine"
	"github.com/jpo/icloud-sync/internal/icloud"
	"github.com/jpo/icloud-sync/internal/models"
	"github.com/jpo/icloud-sync/internal/state"
	"github.com/jpo/icloud-sync/internal/systemd"
)

const Version = "0.2.0"

// ExitError carries a specific process exit code.
type ExitError struct {
	Code int
	Err  error
}

func (e *ExitError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return fmt.Sprintf("exit status %d", e.Code)
}

func configureLogging(verbose bool) {
	level := slog.LevelInfo
	if verbose {
		level = slog.LevelDebug
	}
	handler := slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})
	slog.SetDefault(slog.New(handler))
}

func formatSize(numBytes int64) string {
	units := []string{"B", "KiB", "MiB", "GiB", "TiB"}
	val := float64(numBytes)
	for _, u := range units {
		if val < 1024.0 || u == "TiB" {
			if u == "B" {
				return fmt.Sprintf("%d %s", int64(val), u)
			}
			return fmt.Sprintf("%.1f %s", val, u)
		}
		val /= 1024.0
	}
	return fmt.Sprintf("%d B", numBytes)
}

func formatTS(ts float64) string {
	if ts <= 0 {
		return "-"
	}
	sec := int64(ts)
	return time.Unix(sec, 0).Local().Format("2006-01-02 15:04:05")
}

func formatIntComma(n int) string {
	s := strconv.Itoa(n)
	if n < 0 {
		return "-" + formatIntComma(-n)
	}
	if len(s) <= 3 {
		return s
	}
	var out []byte
	rem := len(s) % 3
	if rem > 0 {
		out = append(out, s[:rem]...)
		if len(s) > rem {
			out = append(out, ',')
		}
	}
	for i := rem; i < len(s); i += 3 {
		if i > rem {
			out = append(out, ',')
		}
		out = append(out, s[i:i+3]...)
	}
	return string(out)
}

func truncatePath(p string, maxLen int) string {
	p = sanitizeTerminal(p)
	if len(p) <= maxLen {
		return p
	}
	if maxLen <= 3 {
		return p[:maxLen]
	}
	return "..." + p[len(p)-(maxLen-3):]
}

// sanitizeTerminal neutralizes ANSI/control characters in untrusted strings (e.g. remote filenames or API errors).
func sanitizeTerminal(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			b.WriteByte('?')
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func promptLine(in *bufio.Reader, out io.Writer, label, def string) (string, error) {
	if def != "" {
		fmt.Fprintf(out, "%s [%s]: ", label, def)
	} else {
		fmt.Fprintf(out, "%s: ", label)
	}
	line, err := in.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	val := strings.TrimSpace(line)
	if val == "" {
		return def, nil
	}
	return val, nil
}

func readPasswordPrompt(out io.Writer, prompt string) (string, error) {
	fmt.Fprint(out, prompt)
	fd := int(os.Stdin.Fd())
	if term.IsTerminal(fd) {
		pw, err := term.ReadPassword(fd)
		fmt.Fprintln(out)
		if err != nil {
			return "", err
		}
		return string(pw), nil
	}
	reader := bufio.NewReader(os.Stdin)
	line, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

// NewRootCmd builds the icloud-sync Cobra command tree.
func NewRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:           "icloud-sync",
		Short:         "Two-way iCloud Drive sync CLI and systemd daemon for Linux.",
		SilenceUsage:  true,
		SilenceErrors: true,
	}

	root.AddCommand(
		newVersionCmd(),
		newInitCmd(),
		newLoginCmd(),
		newReauthCmd(),
		newLogoutCmd(),
		newLsCmd(),
		newDuCmd(),
		newSyncCmd(),
		newDaemonCmd(),
		newStatusCmd(),
		newServiceCmd(),
	)

	return root
}

func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print icloud-sync version.",
		Run: func(cmd *cobra.Command, _ []string) {
			fmt.Fprintf(cmd.OutOrStdout(), "icloud-sync %s\n", Version)
		},
	}
}

func newInitCmd() *cobra.Command {
	var (
		appleID        string
		passwordRef    string
		localDir       string
		conflictPolicy string
		deletePolicy   string
		pollInterval   int
		includeFolders []string
		configPath     string
	)
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Create or update the icloud-sync configuration file.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfgPath := configPath
			if cfgPath == "" {
				cfgPath = config.GetConfigPath()
			}
			existing := config.DefaultConfig()
			if loaded, err := config.Load(cfgPath); err == nil {
				existing = loaded
			}

			reader := bufio.NewReader(cmd.InOrStdin())
			out := cmd.OutOrStdout()

			finalAppleID := appleID
			if !cmd.Flags().Changed("apple-id") {
				v, err := promptLine(reader, out, "Apple ID (email)", existing.AppleID)
				if err != nil {
					return err
				}
				finalAppleID = v
			}

			finalPasswordRef := passwordRef
			if !cmd.Flags().Changed("password-ref") {
				v, err := promptLine(reader, out, "1Password secret reference (e.g. op://Personal/Apple ID/password, blank to prompt)", existing.PasswordRef)
				if err != nil {
					return err
				}
				finalPasswordRef = v
			}

			finalLocalDir := localDir
			if !cmd.Flags().Changed("local-dir") {
				v, err := promptLine(reader, out, "Local sync directory", existing.LocalDir)
				if err != nil {
					return err
				}
				finalLocalDir = v
			}

			finalConflict := config.ConflictPolicy(conflictPolicy)
			if !cmd.Flags().Changed("conflict-policy") {
				v, err := promptLine(reader, out, "Conflict policy (keep-both/prefer-local/prefer-remote)", string(existing.ConflictPolicy))
				if err != nil {
					return err
				}
				finalConflict = config.ConflictPolicy(v)
			}

			finalDelete := config.DeletePolicy(deletePolicy)
			if !cmd.Flags().Changed("delete-policy") {
				v, err := promptLine(reader, out, "Delete policy (trash/delete/ignore)", string(existing.DeletePolicy))
				if err != nil {
					return err
				}
				finalDelete = config.DeletePolicy(v)
			}

			finalPoll := pollInterval
			if !cmd.Flags().Changed("poll-interval") {
				v, err := promptLine(reader, out, "Remote poll interval (seconds)", strconv.Itoa(existing.PollIntervalSeconds))
				if err != nil {
					return err
				}
				n, err := strconv.Atoi(v)
				if err != nil {
					return fmt.Errorf("invalid poll interval %q: %w", v, err)
				}
				finalPoll = n
			}

			var finalInclude []string
			if cmd.Flags().Changed("include-folder") {
				for _, f := range includeFolders {
					f = strings.Trim(strings.TrimSpace(f), "/")
					if f != "" {
						finalInclude = append(finalInclude, f)
					}
				}
			} else {
				v, err := promptLine(reader, out, "Include only specific folders (comma-separated, blank for all)", strings.Join(existing.IncludeFolders, ","))
				if err != nil {
					return err
				}
				for _, part := range strings.Split(v, ",") {
					part = strings.Trim(strings.TrimSpace(part), "/")
					if part != "" {
						finalInclude = append(finalInclude, part)
					}
				}
			}

			cfg := existing
			cfg.AppleID = strings.TrimSpace(finalAppleID)
			cfg.PasswordRef = strings.TrimSpace(finalPasswordRef)
			cfg.LocalDir = config.ExpandPath(finalLocalDir)
			cfg.ConflictPolicy = finalConflict
			cfg.DeletePolicy = finalDelete
			cfg.PollIntervalSeconds = finalPoll
			cfg.IncludeFolders = finalInclude

			saved, err := config.Save(cfg, cfgPath)
			if err != nil {
				return fmt.Errorf("invalid configuration: %w", err)
			}
			// Never recreate a missing local_dir if state.db already tracks synced items
			// (or exists and cannot be read/verified); fail closed to protect the missing-root guard.
			shouldCreateDir := true
			if _, statErr := os.Stat(cfg.LocalDir); errors.Is(statErr, os.ErrNotExist) {
				dbPath := config.GetStateDBPath()
				if _, dbErr := os.Stat(dbPath); dbErr == nil {
					st, openErr := state.Open(dbPath)
					if openErr != nil {
						shouldCreateDir = false
						fmt.Fprintf(out, "Warning: local_dir %s does not exist and existing state.db could not be opened (%v); refusing to recreate an empty directory.\n", cfg.LocalDir, openErr)
					} else {
						files, folders, countErr := st.CountItems()
						_ = st.Close()
						if countErr != nil {
							shouldCreateDir = false
							fmt.Fprintf(out, "Warning: local_dir %s does not exist and existing state.db could not be read (%v); refusing to recreate an empty directory.\n", cfg.LocalDir, countErr)
						} else if (files + folders) > 0 {
							shouldCreateDir = false
							fmt.Fprintf(out, "Warning: local_dir %s does not exist while state.db tracks %d item(s); refusing to recreate an empty directory.\n", cfg.LocalDir, files+folders)
						}
					}
				} else if !errors.Is(dbErr, os.ErrNotExist) {
					shouldCreateDir = false
					fmt.Fprintf(out, "Warning: local_dir %s does not exist and state.db could not be checked (%v); refusing to recreate an empty directory.\n", cfg.LocalDir, dbErr)
				}
			}
			if shouldCreateDir {
				_ = os.MkdirAll(cfg.LocalDir, 0o755)
			}
			fmt.Fprintf(out, "Saved configuration to %s\n", saved)
			fmt.Fprintln(out, "Next step: run 'icloud-sync login' to authenticate with Apple ID + 2FA.")
			return nil
		},
	}

	cmd.Flags().StringVar(&appleID, "apple-id", "", "Apple ID email address")
	cmd.Flags().StringVar(&passwordRef, "password-ref", "", "1Password secret reference, e.g. 'op://Personal/Apple ID/password' (blank to prompt)")
	cmd.Flags().StringVar(&localDir, "local-dir", "", "Local sync folder")
	cmd.Flags().StringVar(&conflictPolicy, "conflict-policy", "", "Conflict policy (keep-both, prefer-local, prefer-remote)")
	cmd.Flags().StringVar(&deletePolicy, "delete-policy", "", "Delete policy (trash, delete, ignore)")
	cmd.Flags().IntVar(&pollInterval, "poll-interval", 300, "Remote poll interval in seconds")
	cmd.Flags().StringArrayVar(&includeFolders, "include-folder", nil, "Restrict sync to specific top-level folder(s); repeatable")
	cmd.Flags().StringVar(&configPath, "config", "", "Custom config path")
	return cmd
}

func performLogin(cmd *cobra.Command, cfg config.SyncConfig, refresh, promptPassword, passwordStdin, useSMS bool) error {
	out := cmd.OutOrStdout()
	if cfg.AppleID == "" {
		return errors.New("apple_id is empty. Run 'icloud-sync init' first")
	}

	ctx := cmd.Context()
	var password string
	if passwordStdin {
		reader := bufio.NewReader(cmd.InOrStdin())
		line, _ := reader.ReadString('\n')
		password = strings.TrimRight(line, "\r\n")
	} else if !promptPassword && cfg.PasswordRef != "" {
		fmt.Fprintf(out, "Fetching password from 1Password (%s)...\n", cfg.PasswordRef)
		pw, err := icloud.ReadPasswordFrom1Password(ctx, cfg.PasswordRef)
		if err != nil {
			return err
		}
		password = pw
	}
	if password == "" {
		pw, err := readPasswordPrompt(out, fmt.Sprintf("Apple ID password for %s: ", cfg.AppleID))
		if err != nil {
			return err
		}
		password = pw
	}
	if password == "" {
		return errors.New("password cannot be empty")
	}

	if refresh {
		_ = icloud.ClearSessionCache("")
		fmt.Fprintln(out, "Cleared cached session cookies to force a fresh 2FA trust window.")
	}

	fmt.Fprintf(out, "Authenticating %s with iCloud...\n", cfg.AppleID)
	client, err := icloud.NewClient(cfg.AppleID, "", cfg.ChinaMainland)
	if err != nil {
		return err
	}
	if err := client.AuthenticateWithPassword(ctx, password); err != nil {
		return fmt.Errorf("authentication failed: %w", err)
	}

	reader := bufio.NewReader(cmd.InOrStdin())
	if client.Requires2FA() {
		fmt.Fprintln(out, "Two-Factor Authentication required.")
		if useSMS {
			if err := client.RequestSMSCode(ctx); err != nil {
				return fmt.Errorf("failed to request SMS code: %w", err)
			}
			fmt.Fprintln(out, "Requested SMS verification code.")
		}
		promptMsg := "Enter the 6-digit code sent to your trusted Apple device (or type 'sms' to request SMS)"
		if client.TwoFactorMode() == "sms" {
			promptMsg = "Enter the 6-digit SMS verification code"
		}
		code, err := promptLine(reader, out, promptMsg, "")
		if err != nil {
			return err
		}
		if strings.EqualFold(code, "sms") {
			if err := client.RequestSMSCode(ctx); err != nil {
				return fmt.Errorf("failed to request SMS code: %w", err)
			}
			fmt.Fprintln(out, "Requested SMS verification code.")
			code, err = promptLine(reader, out, "Enter the 6-digit SMS verification code", "")
			if err != nil {
				return err
			}
		}
		ok, err := client.Validate2FACode(ctx, code)
		if !ok {
			if err != nil {
				return fmt.Errorf("2FA verification failed: %w", err)
			}
			return errors.New("invalid 2FA verification code")
		}
		if err != nil {
			fmt.Fprintf(out, "Warning: could not mark session as trusted (%v). You may be prompted for 2FA sooner.\n", err)
		}
	} else if client.Requires2SA() {
		fmt.Fprintln(out, "Two-Step Authentication required.")
		devices, err := client.ListTrustedDevices(ctx)
		if err != nil {
			return err
		}
		for idx, dev := range devices {
			label := dev.DeviceName
			if label == "" {
				label = "SMS to " + dev.PhoneNumber
			}
			fmt.Fprintf(out, "  [%d] %s\n", idx, label)
		}
		idxStr, err := promptLine(reader, out, "Select trusted device index", "0")
		if err != nil {
			return err
		}
		chosen, err := strconv.Atoi(idxStr)
		if err != nil || chosen < 0 || chosen >= len(devices) {
			return errors.New("invalid device index")
		}
		sent, err := client.SendVerificationCode(ctx, devices[chosen])
		if err != nil || !sent {
			return errors.New("failed to send verification code")
		}
		code, err := promptLine(reader, out, "Enter verification code", "")
		if err != nil {
			return err
		}
		ok, err := client.ValidateVerificationCode(ctx, devices[chosen], code)
		if err != nil || !ok {
			return errors.New("failed to verify code")
		}
	}

	adapter, err := icloud.NewDriveAdapter(ctx, client, cfg.ScanWorkers, cfg.ScanBatchSize)
	if err != nil {
		return fmt.Errorf("logged in, but iCloud Drive check failed: %w\nMake sure 'Access iCloud Data on the Web' is enabled in your Apple Account settings", err)
	}
	topItems, err := adapter.ListDir(ctx, "")
	if err != nil {
		return fmt.Errorf("logged in, but iCloud Drive check failed: %w\nMake sure 'Access iCloud Data on the Web' is enabled in your Apple Account settings", err)
	}
	if store, err := state.Open(config.GetStateDBPath()); err == nil {
		_, _ = store.RecordAuthTime()
		_ = store.Close()
	}
	fmt.Fprintf(out, "Login successful! Connected to iCloud Drive (%d top-level items).\n", len(topItems))

	if systemd.SignalServiceSync() {
		fmt.Fprintln(out, "Signaled running icloud-sync daemon to resume syncing.")
	}
	return nil
}

func newLoginCmd() *cobra.Command {
	var (
		refresh        bool
		promptPassword bool
		passwordStdin  bool
		useSMS         bool
		configPath     string
	)
	cmd := &cobra.Command{
		Use:   "login",
		Short: "Authenticate with Apple ID + 2FA (via 1Password or prompt) and cache the trusted session.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load(configPath)
			if err != nil {
				return err
			}
			return performLogin(cmd, cfg, refresh, promptPassword, passwordStdin, useSMS)
		},
	}
	cmd.Flags().BoolVarP(&refresh, "refresh", "r", false, "Clear cached cookies and force a fresh 2FA session")
	cmd.Flags().BoolVar(&promptPassword, "prompt-password", false, "Prompt for password instead of using 1Password")
	cmd.Flags().BoolVar(&passwordStdin, "password-stdin", false, "Read Apple ID password from stdin")
	cmd.Flags().BoolVar(&useSMS, "sms", false, "Request SMS verification code during 2FA")
	cmd.Flags().StringVar(&configPath, "config", "", "Custom config path")
	return cmd
}

func newReauthCmd() *cobra.Command {
	var (
		promptPassword bool
		useSMS         bool
		configPath     string
	)
	cmd := &cobra.Command{
		Use:   "reauth",
		Short: "Refresh iCloud 2FA authentication (~every 30 days) using 1Password or prompt.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load(configPath)
			if err != nil {
				return err
			}
			return performLogin(cmd, cfg, true, promptPassword, false, useSMS)
		},
	}
	cmd.Flags().BoolVar(&promptPassword, "prompt-password", false, "Prompt for password instead of using 1Password")
	cmd.Flags().BoolVar(&useSMS, "sms", false, "Request SMS verification code during 2FA")
	cmd.Flags().StringVar(&configPath, "config", "", "Custom config path")
	return cmd
}

func newLogoutCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "logout",
		Short: "Clear cached iCloud session cookies.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := icloud.ClearSessionCache(""); err != nil {
				return err
			}
			dbPath := config.GetStateDBPath()
			if _, err := os.Stat(dbPath); err == nil {
				if store, err := state.Open(dbPath); err == nil {
					_ = store.DeleteMeta("last_auth_at")
					_ = store.Close()
				}
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Cleared session cache at %s\n", config.GetSessionDir())
			return nil
		},
	}
}

func newLsCmd() *cobra.Command {
	var (
		configPath string
		verbose    bool
	)
	cmd := &cobra.Command{
		Use:   "ls [PATH]",
		Short: "List files and folders in remote iCloud Drive.",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			configureLogging(verbose)
			cfg, err := config.Load(configPath)
			if err != nil {
				return err
			}
			target := ""
			if len(args) > 0 {
				target = args[0]
			}
			adapter, err := icloud.Connect(cmd.Context(), cfg, "")
			if err != nil {
				return err
			}
			items, err := adapter.ListDir(cmd.Context(), target)
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "iCloud Drive: /%s\n", strings.Trim(target, "/"))
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "TYPE\tSIZE\tMODIFIED\tNAME")
			for _, item := range items {
				kind := string(item.ItemType)
				if item.IsAppLibrary {
					kind = "app"
				}
				sizeStr := "-"
				if item.ItemType != models.ItemTypeFolder {
					sizeStr = formatSize(item.Size)
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", kind, sizeStr, formatTS(item.Mtime), sanitizeTerminal(path.Base(item.RelPath)))
			}
			_ = tw.Flush()
			return nil
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "Custom config path")
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "Verbose debug logging")
	return cmd
}

func newDuCmd() *cobra.Command {
	var (
		sortBy     string
		limit      int
		configPath string
		verbose    bool
	)
	cmd := &cobra.Command{
		Use:   "du [PATH]",
		Short: "Show server-side file counts and storage usage for a remote iCloud Drive folder.",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			configureLogging(verbose)
			if sortBy != "size" && sortBy != "files" && sortBy != "name" {
				return errors.New("--sort must be one of 'size', 'files', or 'name'")
			}
			cfg, err := config.Load(configPath)
			if err != nil {
				return err
			}
			target := ""
			if len(args) > 0 {
				target = args[0]
			}
			adapter, err := icloud.Connect(cmd.Context(), cfg, "")
			if err != nil {
				return err
			}
			items, err := adapter.ListDir(cmd.Context(), target)
			if err != nil {
				return err
			}

			itemBytes := func(it models.RemoteItem) int64 {
				if it.ItemType == models.ItemTypeFolder {
					if it.AssetQuota != nil {
						return *it.AssetQuota
					}
					return 0
				}
				return it.Size
			}
			itemFiles := func(it models.RemoteItem) int {
				if it.ItemType == models.ItemTypeFolder {
					if it.FileCount != nil {
						return *it.FileCount
					}
					return 0
				}
				return 1
			}

			sort.Slice(items, func(i, j int) bool {
				switch sortBy {
				case "size":
					bi, bj := itemBytes(items[i]), itemBytes(items[j])
					if bi != bj {
						return bi > bj
					}
					fi, fj := itemFiles(items[i]), itemFiles(items[j])
					if fi != fj {
						return fi > fj
					}
				case "files":
					fi, fj := itemFiles(items[i]), itemFiles(items[j])
					if fi != fj {
						return fi > fj
					}
					bi, bj := itemBytes(items[i]), itemBytes(items[j])
					if bi != bj {
						return bi > bj
					}
				}
				return strings.ToLower(items[i].RelPath) < strings.ToLower(items[j].RelPath)
			})

			var totalBytes int64
			var totalFiles int
			for _, it := range items {
				totalBytes += itemBytes(it)
				totalFiles += itemFiles(it)
			}
			shown := items
			if limit > 0 && len(shown) > limit {
				shown = items[:limit]
			}

			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "iCloud Drive Usage: /%s\n", strings.Trim(target, "/"))
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "TYPE\tFILES\tDIRECT\tSIZE\tNAME")
			for _, it := range shown {
				kind := string(it.ItemType)
				if it.IsAppLibrary {
					kind = "app"
				}
				filesStr := "-"
				if it.ItemType != models.ItemTypeFolder || it.FileCount != nil {
					filesStr = formatIntComma(itemFiles(it))
				}
				directStr := "-"
				if it.DirectChildrenCount != nil {
					directStr = formatIntComma(*it.DirectChildrenCount)
				}
				sizeStr := "-"
				if it.ItemType != models.ItemTypeFolder || it.AssetQuota != nil {
					sizeStr = formatSize(itemBytes(it))
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", kind, filesStr, directStr, sizeStr, sanitizeTerminal(path.Base(it.RelPath)))
			}
			_ = tw.Flush()

			truncated := ""
			if len(shown) < len(items) {
				truncated = fmt.Sprintf(" (showing top %d of %d)", len(shown), len(items))
			}
			fmt.Fprintf(out, "Total: %s files, %s across %d entries%s\n",
				formatIntComma(totalFiles), formatSize(totalBytes), len(items), truncated)
			return nil
		},
	}
	cmd.Flags().StringVarP(&sortBy, "sort", "s", "size", "Sort by 'size', 'files', or 'name'")
	cmd.Flags().IntVarP(&limit, "limit", "n", 30, "Maximum rows to display (0 = all)")
	cmd.Flags().StringVar(&configPath, "config", "", "Custom config path")
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "Verbose debug logging")
	return cmd
}

func newSyncCmd() *cobra.Command {
	var (
		dryRun     bool
		fullScan   bool
		rebindRoot bool
		quiet      bool
		verbose    bool
		configPath string
	)
	cmd := &cobra.Command{
		Use:   "sync",
		Short: "Run a single two-way sync pass between local_dir and iCloud Drive.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			configureLogging(verbose)
			cfg, err := config.Load(configPath)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			isTTY := term.IsTerminal(int(os.Stdout.Fd()))
			showProgress := !quiet && !verbose

			lock, err := engine.AcquireSyncLock("", false)
			if err != nil {
				if errors.Is(err, models.ErrSyncLocked) {
					return &ExitError{Code: 2, Err: err}
				}
				return err
			}
			defer lock.Release()

			store, err := state.Open(config.GetStateDBPath())
			if err != nil {
				return err
			}
			defer store.Close()

			clearLine := func() {
				if isTTY && showProgress {
					fmt.Fprint(out, "\r\033[K")
				}
			}
			statusLine := func(msg string) {
				if !showProgress {
					return
				}
				if isTTY {
					fmt.Fprintf(out, "\r\033[K%s", msg)
				}
			}

			statusLine("Connecting to iCloud Drive...")
			adapter, err := icloud.Connect(cmd.Context(), cfg, "")
			if err != nil {
				clearLine()
				return err
			}

			var prog *engine.SyncProgress
			if showProgress {
				currentSubtree := ""
				prog = &engine.SyncProgress{
					OnPhase: func(phase string) {
						switch phase {
						case "scan_local":
							statusLine("Scanning local directory...")
						case "scan_remote":
							if fullScan {
								statusLine("Inspecting iCloud Drive root (full)...")
							} else {
								statusLine("Inspecting iCloud Drive root...")
							}
						case "plan":
							statusLine("Computing 3-way sync plan...")
						}
					},
					OnStatus: func(msg string) {
						clearLine()
						fmt.Fprintln(out, msg)
					},
					OnSubtreeStart: func(idx, total int, unitRel string, estFiles *int) {
						hint := ""
						if estFiles != nil {
							hint = fmt.Sprintf(" (~%s files)", formatIntComma(*estFiles))
						}
						currentSubtree = fmt.Sprintf("[%d/%d] %s", idx, total, sanitizeTerminal(unitRel))
						statusLine(fmt.Sprintf("Scanning %s%s...", currentSubtree, hint))
					},
					OnScanRemote: func(folders, items int, currentPath string) {
						short := truncatePath(currentPath, 42)
						prefix := ""
						if currentSubtree != "" {
							prefix = currentSubtree + ": "
						}
						statusLine(fmt.Sprintf("Scanning %s%d dirs, %d items (%s)", prefix, folders, items, short))
					},
					OnSubtreeDone: func(idx, total int, unitRel string, unitRes *models.SyncResult) {
						if unitRes == nil {
							return
						}
						if dryRun {
							if len(unitRes.ActionsPlanned) > 0 {
								clearLine()
								fmt.Fprintf(out, "[%d/%d] %s: %d action(s) planned\n", idx, total, sanitizeTerminal(unitRel), len(unitRes.ActionsPlanned))
							}
							return
						}
						if unitRes.HasChanges() || len(unitRes.Errors) > 0 {
							var parts []string
							if len(unitRes.Downloaded) > 0 {
								parts = append(parts, fmt.Sprintf("↓%d", len(unitRes.Downloaded)))
							}
							if len(unitRes.Uploaded) > 0 {
								parts = append(parts, fmt.Sprintf("↑%d", len(unitRes.Uploaded)))
							}
							if n := len(unitRes.MkdirLocal) + len(unitRes.MkdirRemote); n > 0 {
								parts = append(parts, fmt.Sprintf("+%d dirs", n))
							}
							if n := len(unitRes.DeletedLocal) + len(unitRes.DeletedRemote); n > 0 {
								parts = append(parts, fmt.Sprintf("-%d", n))
							}
							if len(unitRes.Conflicts) > 0 {
								parts = append(parts, fmt.Sprintf("!%d conflicts", len(unitRes.Conflicts)))
							}
							if len(unitRes.Errors) > 0 {
								parts = append(parts, fmt.Sprintf("%d errors", len(unitRes.Errors)))
							}
							clearLine()
							fmt.Fprintf(out, "✓ [%d/%d] %s (%s)\n", idx, total, sanitizeTerminal(unitRel), strings.Join(parts, " "))
						}
					},
					OnActionStart: func(idx, total int, act models.SyncAction) {
						sizeHint := ""
						if act.RemoteItem != nil && act.RemoteItem.Size > 0 {
							sizeHint = fmt.Sprintf(" (%s)", formatSize(act.RemoteItem.Size))
						} else if act.LocalItem != nil && act.LocalItem.Size > 0 {
							sizeHint = fmt.Sprintf(" (%s)", formatSize(act.LocalItem.Size))
						}
						statusLine(fmt.Sprintf("[%d/%d] %s: %s%s", idx, total, act.Kind, truncatePath(act.RelPath, 46), sizeHint))
					},
					OnActionDone: func(_, _ int, act models.SyncAction, err error) {
						if err != nil {
							clearLine()
							fmt.Fprintf(out, "Error (%s %s): %s\n", act.Kind, sanitizeTerminal(act.RelPath), sanitizeTerminal(err.Error()))
						}
					},
				}
			}

			eng := engine.New(cfg, store, adapter)
			result, err := eng.RunSync(cmd.Context(), engine.SyncOptions{
				DryRun:     dryRun,
				FullScan:   fullScan,
				RebindRoot: rebindRoot,
				Progress:   prog,
			})
			clearLine()
			if err != nil {
				return err
			}

			if dryRun {
				if len(result.ActionsPlanned) == 0 {
					fmt.Fprintln(out, "Already in sync (no actions needed).")
					return nil
				}
				fmt.Fprintln(out, "Planned Sync Actions (dry-run)")
				tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
				fmt.Fprintln(tw, "ACTION\tTYPE\tPATH\tREASON")
				for _, a := range result.ActionsPlanned {
					fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", a.Kind, a.ItemType, sanitizeTerminal(a.RelPath), sanitizeTerminal(a.Reason))
				}
				_ = tw.Flush()
				return nil
			}

			fmt.Fprintf(out,
				"Sync complete: uploaded=%d, downloaded=%d, mkdir_local=%d, mkdir_remote=%d, deleted_local=%d, deleted_remote=%d, conflicts=%d, skipped=%d, errors=%d\n",
				len(result.Uploaded), len(result.Downloaded),
				len(result.MkdirLocal), len(result.MkdirRemote),
				len(result.DeletedLocal), len(result.DeletedRemote),
				len(result.Conflicts), len(result.Skipped), len(result.Errors),
			)
			if len(result.Conflicts) > 0 {
				fmt.Fprintln(out, "Conflicts preserved (keep-both):")
				for _, c := range result.Conflicts {
					fmt.Fprintf(out, "  %s  ->  local copy kept at %s\n", sanitizeTerminal(c.OriginalPath), sanitizeTerminal(c.ConflictCopy))
				}
			}
			if len(result.Skipped) > 0 {
				fmt.Fprintln(out, "Skipped items:")
				for _, s := range result.Skipped {
					fmt.Fprintf(out, "  %s: %s\n", sanitizeTerminal(s.RelPath), sanitizeTerminal(s.Message))
				}
			}
			if len(result.Errors) > 0 {
				fmt.Fprintln(out, "Errors:")
				for _, e := range result.Errors {
					fmt.Fprintf(out, "  %s: %s\n", sanitizeTerminal(e.RelPath), sanitizeTerminal(e.Message))
				}
				return &ExitError{Code: 1}
			}
			return nil
		},
	}
	cmd.Flags().BoolVarP(&dryRun, "dry-run", "n", false, "Preview changes without applying")
	cmd.Flags().BoolVar(&fullScan, "full", false, "Force full deep remote scan (ignore cached folder stats)")
	cmd.Flags().BoolVar(&rebindRoot, "rebind-root", false, "Explicitly bind the existing local_dir identity to state.db while preserving baseline and pending edits")
	cmd.Flags().BoolVarP(&quiet, "quiet", "q", false, "Suppress live progress display")
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "Verbose debug logging")
	cmd.Flags().StringVar(&configPath, "config", "", "Custom config path")
	return cmd
}

func newDaemonCmd() *cobra.Command {
	var (
		verbose    bool
		configPath string
	)
	cmd := &cobra.Command{
		Use:   "daemon",
		Short: "Run the continuous local watcher + periodic remote poller daemon.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			configureLogging(verbose)
			cfg, err := config.Load(configPath)
			if err != nil {
				return err
			}
			d := daemon.New(cfg, daemon.Options{})
			return d.RunForever(cmd.Context(), true)
		},
	}
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "Verbose debug logging")
	cmd.Flags().StringVar(&configPath, "config", "", "Custom config path")
	return cmd
}

func newStatusCmd() *cobra.Command {
	var configPath string
	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show configuration, auth state, baseline stats, last sync, and service state.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfgPath := configPath
			if cfgPath == "" {
				cfgPath = config.GetConfigPath()
			}
			out := cmd.OutOrStdout()
			fmt.Fprintln(out, "icloud-sync Status")
			tw := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
			fmt.Fprintf(tw, "Config path\t%s\n", cfgPath)

			if _, err := os.Stat(cfgPath); err == nil {
				if cfg, err := config.Load(cfgPath); err == nil {
					appleID := cfg.AppleID
					if appleID == "" {
						appleID = "(not set)"
					}
					fmt.Fprintf(tw, "Apple ID\t%s\n", appleID)
					fmt.Fprintf(tw, "Local directory\t%s\n", cfg.LocalDir)
					inc := "(all)"
					if len(cfg.IncludeFolders) > 0 {
						inc = strings.Join(cfg.IncludeFolders, ", ")
					}
					fmt.Fprintf(tw, "Include folders\t%s\n", inc)
					fmt.Fprintf(tw, "Policies\tconflict=%s, delete=%s\n", cfg.ConflictPolicy, cfg.DeletePolicy)
					fmt.Fprintf(tw, "Intervals\tpoll=%ds, debounce=%ds\n", cfg.PollIntervalSeconds, cfg.DebounceSeconds)
					if cfg.PasswordRef != "" {
						opState := "op CLI not found"
						if icloud.Is1PasswordAvailable() {
							opState = "op CLI ready"
						}
						fmt.Fprintf(tw, "1Password secret\t%s (%s)\n", cfg.PasswordRef, opState)
					} else {
						fmt.Fprintf(tw, "Password source\tprompt on login/reauth\n")
					}
				} else {
					fmt.Fprintf(tw, "Config status\tinvalid (%v)\n", err)
				}
			} else {
				fmt.Fprintf(tw, "Config status\tnot initialized (run 'icloud-sync init')\n")
			}

			sessState := "none"
			if icloud.HasCachedSession("") {
				sessState = "present"
			}
			fmt.Fprintf(tw, "Cached 2FA session\t%s\n", sessState)
			fmt.Fprintf(tw, "systemd user service\t%s\n", systemd.GetServiceState())

			dbPath := config.GetStateDBPath()
			if _, err := os.Stat(dbPath); err == nil {
				if store, err := state.Open(dbPath); err == nil {
					files, folders, _ := store.CountItems()
					lastRun, _ := store.GetLastRun()
					lastAuth, _ := store.GetLastAuthTime()
					_ = store.Close()

					if lastAuth != nil {
						ageDays := int((float64(time.Now().Unix()) - *lastAuth) / 86400)
						if ageDays < 0 {
							ageDays = 0
						}
						remaining := 30 - ageDays
						if remaining < 0 {
							remaining = 0
						}
						authText := fmt.Sprintf("%s (%dd ago; ~%dd left)", formatTS(*lastAuth), ageDays, remaining)
						if ageDays >= 25 {
							authText += " — run 'icloud-sync reauth' soon"
						}
						fmt.Fprintf(tw, "Last auth refresh\t%s\n", authText)
					}
					fmt.Fprintf(tw, "Tracked items\t%d files, %d folders\n", files, folders)
					if lastRun != nil {
						fmt.Fprintf(tw, "Last sync\t%s at %s (up=%d, down=%d, conflicts=%d, errors=%d)\n",
							lastRun.Status, formatTS(lastRun.FinishedAt),
							lastRun.Uploaded, lastRun.Downloaded, lastRun.Conflicts, lastRun.Errors)
						if lastRun.Message != "" {
							fmt.Fprintf(tw, "Last message\t%s\n", sanitizeTerminal(lastRun.Message))
						}
					}
				}
			} else {
				fmt.Fprintf(tw, "Tracked items\t0 (never synced)\n")
			}
			_ = tw.Flush()
			return nil
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "Custom config path")
	return cmd
}

func newServiceCmd() *cobra.Command {
	svc := &cobra.Command{
		Use:   "service",
		Short: "Manage the systemd --user background sync daemon.",
	}

	var enable bool
	installCmd := &cobra.Command{
		Use:   "install",
		Short: "Install the systemd --user service unit for icloud-sync.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			unitPath, err := systemd.InstallService(enable, "")
			if err != nil {
				return fmt.Errorf("failed to install service: %w", err)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Installed systemd user unit: %s\n", unitPath)
			if enable {
				fmt.Fprintln(cmd.OutOrStdout(), "Service enabled and started.")
			} else {
				fmt.Fprintln(cmd.OutOrStdout(), "Run 'icloud-sync service start' when ready.")
			}
			return nil
		},
	}
	installCmd.Flags().BoolVar(&enable, "enable", true, "Enable and start immediately")

	uninstallCmd := &cobra.Command{
		Use:   "uninstall",
		Short: "Stop, disable, and remove the systemd --user service unit.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			existed, err := systemd.UninstallService()
			if err != nil {
				return err
			}
			if existed {
				fmt.Fprintf(cmd.OutOrStdout(), "Removed %s\n", systemd.GetUnitPath())
			} else {
				fmt.Fprintln(cmd.OutOrStdout(), "Service unit was not installed.")
			}
			return nil
		},
	}

	makeActionCmd := func(name, short, successMsg string) *cobra.Command {
		return &cobra.Command{
			Use:   name,
			Short: short,
			RunE: func(cmd *cobra.Command, _ []string) error {
				res := systemd.ServiceAction(name)
				if res.ExitCode != 0 {
					msg := strings.TrimSpace(res.Stderr)
					if msg == "" {
						msg = fmt.Sprintf("failed to %s service", name)
					}
					return &ExitError{Code: res.ExitCode, Err: errors.New(msg)}
				}
				fmt.Fprintln(cmd.OutOrStdout(), successMsg)
				return nil
			},
		}
	}

	statusCmd := &cobra.Command{
		Use:   "status",
		Short: "Show systemd --user status for icloud-sync.",
		Run: func(cmd *cobra.Command, _ []string) {
			res := systemd.ServiceAction("status")
			out := res.Stdout
			if out == "" {
				out = res.Stderr
			}
			fmt.Fprintln(cmd.OutOrStdout(), strings.TrimRight(out, "\n"))
		},
	}

	var lines int
	var follow bool
	logsCmd := &cobra.Command{
		Use:   "logs",
		Short: "View journalctl logs for the icloud-sync user service.",
		RunE: func(_ *cobra.Command, _ []string) error {
			rc := systemd.TailServiceLogs(lines, follow)
			if rc != 0 {
				return &ExitError{Code: rc}
			}
			return nil
		},
	}
	logsCmd.Flags().IntVarP(&lines, "lines", "n", 50, "Number of log lines")
	logsCmd.Flags().BoolVarP(&follow, "follow", "f", false, "Follow log output")

	svc.AddCommand(
		installCmd,
		uninstallCmd,
		makeActionCmd("start", "Start the systemd --user service.", "Service started."),
		makeActionCmd("stop", "Stop the systemd --user service.", "Service stopped."),
		makeActionCmd("restart", "Restart the systemd --user service.", "Service restarted."),
		statusCmd,
		logsCmd,
	)
	return svc
}

// Execute runs the CLI and returns the process exit code.
func Execute() int {
	root := NewRootCmd()
	if err := root.Execute(); err != nil {
		var exitErr *ExitError
		if errors.As(err, &exitErr) {
			if exitErr.Err != nil {
				fmt.Fprintf(os.Stderr, "Error: %v\n", exitErr.Err)
			}
			return exitErr.Code
		}
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		return 1
	}
	return 0
}
