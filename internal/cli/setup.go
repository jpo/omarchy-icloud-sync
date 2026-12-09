package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/jpo/omarchy-icloud-sync/internal/config"
	"github.com/jpo/omarchy-icloud-sync/internal/icloud"
	"github.com/jpo/omarchy-icloud-sync/internal/systemd"
)

// Injectable hooks for deterministic unit testing of interactive setup and login flows.
var (
	opAvailableFn      = icloud.Is1PasswordAvailable
	opReadPasswordFn   = icloud.ReadPasswordFrom1Password
	opTestSecretRefFn  = icloud.Test1PasswordSecretRef
	opSearchAppleFn    = icloud.Search1PasswordAppleItems
	opResolveRefFn     = icloud.Resolve1PasswordPasswordRef
	hasCachedSessionFn = func() bool { return icloud.HasCachedSession("") }
	serviceStateFn     = systemd.GetServiceState
	serviceInstallFn   = systemd.InstallService
	serviceSignalFn    = systemd.SignalServiceSync
	serviceActionFn    = systemd.ServiceAction
	setupLoginFn       = func(cmd *cobra.Command, cfg config.SyncConfig, reader *bufio.Reader, refresh, promptPassword bool) error {
		return performLoginWithReader(cmd, cfg, reader, refresh, promptPassword, false, false)
	}
)

func promptYesNo(in *bufio.Reader, out io.Writer, question string, defaultYes bool) (bool, error) {
	hint := "[y/N]"
	if defaultYes {
		hint = "[Y/n]"
	}
	fmt.Fprintf(out, "%s %s: ", question, hint)
	line, err := in.ReadString('\n')
	if err != nil {
		if errors.Is(err, io.EOF) {
			if line == "" {
				return false, io.EOF
			}
		} else {
			return defaultYes, err
		}
	}
	ans := strings.ToLower(strings.TrimSpace(line))
	if ans == "" {
		return defaultYes, nil
	}
	return ans == "y" || ans == "yes", nil
}

func promptAppleID(in *bufio.Reader, out io.Writer, current string) (string, error) {
	for {
		val, err := promptLine(in, out, "Apple ID email", current)
		if err != nil {
			return "", err
		}
		val = strings.TrimSpace(val)
		if val == "" {
			fmt.Fprintln(out, "Please enter your Apple ID email address (e.g. you@icloud.com).")
			continue
		}
		if !strings.Contains(val, "@") || strings.ContainsAny(val, " \t\r\n") {
			fmt.Fprintln(out, "That doesn't look like an email address. Please try again.")
			continue
		}
		return val, nil
	}
}

func configurePasswordSource(ctx context.Context, in *bufio.Reader, out io.Writer, appleID, existingRef string) (string, error) {
	fmt.Fprintln(out, "Your Apple ID password is only used when signing in (~every 30 days) and is never saved in plain text.")
	if !opAvailableFn() {
		fmt.Fprintln(out, "You'll be prompted for your password when signing in.")
		return "", nil
	}

	for {
		fmt.Fprintln(out)
		fmt.Fprintln(out, "How would you like to provide your Apple ID password?")
		fmt.Fprintln(out, "  [1] Find it automatically in 1Password (recommended)")
		fmt.Fprintln(out, "  [2] Type it manually when signing in")
		nextIdx := 3
		keepIdx := -1
		if existingRef != "" {
			keepIdx = nextIdx
			fmt.Fprintf(out, "  [%d] Keep current 1Password reference (%s)\n", keepIdx, sanitizeTerminal(existingRef))
			nextIdx++
		}
		manualRefIdx := nextIdx
		fmt.Fprintf(out, "  [%d] Enter a 1Password op:// reference manually\n", manualRefIdx)

		defaultChoice := "1"
		if existingRef != "" {
			defaultChoice = strconv.Itoa(keepIdx)
		}
		choice, err := promptLine(in, out, "Choose an option", defaultChoice)
		if err != nil {
			return "", err
		}
		switch strings.TrimSpace(choice) {
		case "1":
			ref, ok, err := pickFrom1Password(ctx, in, out, appleID)
			if err != nil {
				return "", err
			}
			if ok {
				return ref, nil
			}
		case "2":
			fmt.Fprintln(out, "OK — icloud-sync will prompt for your password whenever signing in (no password is saved to disk).")
			return "", nil
		default:
			if keepIdx > 0 && strings.TrimSpace(choice) == strconv.Itoa(keepIdx) {
				fmt.Fprintf(out, "Verifying 1Password reference (%s)...\n", sanitizeTerminal(existingRef))
				if err := opTestSecretRefFn(ctx, existingRef); err != nil {
					fmt.Fprintf(out, "Could not read %s:\n  %s\n", sanitizeTerminal(existingRef), sanitizeTerminal(icloud.Diagnose1PasswordError(err)))
					continue
				}
				fmt.Fprintln(out, "Verified 1Password reference.")
				return existingRef, nil
			}
			if strings.TrimSpace(choice) == strconv.Itoa(manualRefIdx) {
				ref, ok, err := promptManual1PasswordRef(ctx, in, out, existingRef)
				if err != nil {
					return "", err
				}
				if ok {
					return ref, nil
				}
				continue
			}
			fmt.Fprintln(out, "Please choose one of the numbered options above.")
		}
	}
}

func promptManual1PasswordRef(ctx context.Context, in *bufio.Reader, out io.Writer, existingRef string) (string, bool, error) {
	for {
		ref, err := promptLine(in, out, "1Password secret reference (op://Vault/Item/password, or blank to go back)", existingRef)
		if err != nil {
			return "", false, err
		}
		ref = strings.TrimSpace(ref)
		if ref == "" {
			return "", false, nil
		}
		if !strings.HasPrefix(ref, "op://") {
			fmt.Fprintln(out, "A 1Password secret reference must start with 'op://'.")
			continue
		}
		fmt.Fprintf(out, "Verifying %s...\n", sanitizeTerminal(ref))
		if err := opTestSecretRefFn(ctx, ref); err != nil {
			fmt.Fprintf(out, "Could not read that reference:\n  %s\n", sanitizeTerminal(icloud.Diagnose1PasswordError(err)))
			retry, rErr := promptYesNo(in, out, "Try another op:// reference?", true)
			if rErr != nil {
				return "", false, rErr
			}
			if !retry {
				return "", false, nil
			}
			continue
		}
		fmt.Fprintln(out, "Verified 1Password reference.")
		return ref, true, nil
	}
}

func pickFrom1Password(ctx context.Context, in *bufio.Reader, out io.Writer, appleID string) (string, bool, error) {
	for {
		fmt.Fprintln(out, "Searching 1Password for Apple / iCloud logins (approve in 1Password if prompted)...")
		items, err := opSearchAppleFn(ctx, appleID)
		if err != nil {
			fmt.Fprintf(out, "\n1Password lookup failed:\n  %s\n\n", sanitizeTerminal(icloud.Diagnose1PasswordError(err)))
			action, pErr := promptLine(in, out, "Press [r] to retry after enabling CLI integration, or [m] to type password manually", "r")
			if pErr != nil {
				return "", false, pErr
			}
			if strings.EqualFold(strings.TrimSpace(action), "r") {
				continue
			}
			return "", false, nil
		}

		if len(items) == 0 {
			fmt.Fprintln(out, "No Apple or iCloud login items were found in 1Password.")
			useManual, pErr := promptYesNo(in, out, "Type your Apple ID password manually instead?", true)
			if pErr != nil {
				return "", false, pErr
			}
			if useManual {
				return "", true, nil
			}
			return "", false, nil
		}

		fmt.Fprintln(out)
		fmt.Fprintln(out, "Matching 1Password items:")
		for i, it := range items {
			desc := sanitizeTerminal(it.Title)
			if it.Username != "" {
				desc += fmt.Sprintf(" (%s)", sanitizeTerminal(it.Username))
			}
			if it.VaultName != "" {
				desc += fmt.Sprintf(" — %s", sanitizeTerminal(it.VaultName))
			}
			fmt.Fprintf(out, "  [%d] %s\n", i+1, desc)
		}
		fmt.Fprintln(out, "  [0] Back / choose another option")

		sel, err := promptLine(in, out, "Select your Apple ID login", "1")
		if err != nil {
			return "", false, err
		}
		idx, convErr := strconv.Atoi(strings.TrimSpace(sel))
		if convErr != nil || idx < 0 || idx > len(items) {
			fmt.Fprintln(out, "Invalid selection. Please enter a number from the list.")
			continue
		}
		if idx == 0 {
			return "", false, nil
		}

		chosen := items[idx-1]
		ref, err := opResolveRefFn(ctx, chosen)
		if err != nil {
			fmt.Fprintf(out, "Could not inspect selected item:\n  %s\n", sanitizeTerminal(icloud.Diagnose1PasswordError(err)))
			continue
		}
		fmt.Fprintf(out, "Verifying 1Password reference (%s)...\n", sanitizeTerminal(ref))
		if err := opTestSecretRefFn(ctx, ref); err != nil {
			fmt.Fprintf(out, "Could not read password from that item:\n  %s\n", sanitizeTerminal(icloud.Diagnose1PasswordError(err)))
			continue
		}
		fmt.Fprintln(out, "Verified 1Password reference.")
		return ref, true, nil
	}
}

func newSetupCmd() *cobra.Command {
	var (
		configPath  string
		skipLogin   bool
		skipService bool
	)

	cmd := &cobra.Command{
		Use:   "setup",
		Short: "Guided step-by-step setup wizard for iCloud Drive sync.",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfgPath := configPath
			if cfgPath == "" {
				cfgPath = config.GetConfigPath()
			}
			existing := config.DefaultConfig()
			existingLoaded := false
			if loaded, err := config.Load(cfgPath); err == nil {
				existing = loaded
				existingLoaded = true
			}

			reader := bufio.NewReader(cmd.InOrStdin())
			out := cmd.OutOrStdout()
			ctx := cmd.Context()

			fmt.Fprintln(out, "iCloud Drive Setup")
			fmt.Fprintln(out, "------------------")
			fmt.Fprintln(out, "This wizard configures your Apple ID, signs in with 2FA, and enables automatic background sync.")
			fmt.Fprintln(out)

			// Step 1: Account & folder
			fmt.Fprintln(out, "Step 1 of 4: Account & Sync Folder")
			appleID, err := promptAppleID(reader, out, existing.AppleID)
			if err != nil {
				return err
			}
			localDir, err := promptLine(reader, out, "Local sync folder", existing.LocalDir)
			if err != nil {
				return err
			}

			cfg := existing
			cfg.AppleID = appleID
			cfg.LocalDir = config.ExpandPath(localDir)

			customizeAdv, err := promptYesNo(reader, out, "Customize advanced sync settings (conflict/delete policy, specific folders)?", false)
			if err != nil {
				return err
			}
			if customizeAdv {
				v, err := promptLine(reader, out, "Conflict policy (keep-both/prefer-local/prefer-remote)", string(cfg.ConflictPolicy))
				if err != nil {
					return err
				}
				cfg.ConflictPolicy = config.ConflictPolicy(v)

				v, err = promptLine(reader, out, "Delete policy (trash/delete/ignore)", string(cfg.DeletePolicy))
				if err != nil {
					return err
				}
				cfg.DeletePolicy = config.DeletePolicy(v)

				v, err = promptLine(reader, out, "Remote poll interval (seconds)", strconv.Itoa(cfg.PollIntervalSeconds))
				if err != nil {
					return err
				}
				n, err := strconv.Atoi(v)
				if err != nil {
					return fmt.Errorf("invalid poll interval %q: %w", v, err)
				}
				cfg.PollIntervalSeconds = n

				v, err = promptLine(reader, out, "Include only specific folders (comma-separated, blank for all)", strings.Join(cfg.IncludeFolders, ","))
				if err != nil {
					return err
				}
				var inc []string
				for _, part := range strings.Split(v, ",") {
					part = strings.Trim(strings.TrimSpace(part), "/")
					if part != "" {
						inc = append(inc, part)
					}
				}
				cfg.IncludeFolders = inc
			}

			// Step 2: Password / 1Password
			fmt.Fprintln(out)
			fmt.Fprintln(out, "Step 2 of 4: Password Setup")
			passwordRef, err := configurePasswordSource(ctx, reader, out, cfg.AppleID, cfg.PasswordRef)
			if err != nil {
				return err
			}
			cfg.PasswordRef = passwordRef
			cfg.Normalize()
			configChanged := !existingLoaded || !reflect.DeepEqual(existing, cfg)

			savedPath, err := config.Save(cfg, cfgPath)
			if err != nil {
				return fmt.Errorf("invalid configuration: %w", err)
			}
			ensureLocalDirSafe(out, cfg.LocalDir)
			fmt.Fprintf(out, "Saved configuration to %s\n", savedPath)

			customExecStart := ""
			if configPath != "" {
				defaultPath := config.GetConfigPath()
				absSaved, err1 := filepath.Abs(savedPath)
				absDefault, err2 := filepath.Abs(defaultPath)
				if err1 != nil || err2 != nil || filepath.Clean(absSaved) != filepath.Clean(absDefault) {
					customExecStart = systemd.ResolveExecStartWithConfig(savedPath)
				}
			}

			// Step 3: Sign in to Apple ID + 2FA
			if !skipLogin {
				fmt.Fprintln(out)
				fmt.Fprintln(out, "Step 3 of 4: Sign in to Apple ID (2FA)")
				appleIDChanged := existing.AppleID != "" && !strings.EqualFold(existing.AppleID, cfg.AppleID)
				doLogin := true
				forceRefresh := appleIDChanged
				if !appleIDChanged && hasCachedSessionFn() {
					fmt.Fprintln(out, "You're already signed in with a cached trusted iCloud session (no password needed until it expires).")
					reauth, err := promptYesNo(reader, out, "Sign in again anyway (prompts for password + 2FA)?", false)
					if err != nil {
						return err
					}
					doLogin = reauth
					forceRefresh = reauth
					if !doLogin {
						fmt.Fprintln(out, "Keeping existing iCloud session.")
					}
				}
				for doLogin {
					err := setupLoginFn(cmd, cfg, reader, forceRefresh, false)
					if err == nil {
						break
					}
					fmt.Fprintf(out, "\nSign-in failed: %s\n", sanitizeTerminal(err.Error()))
					retry, rErr := promptYesNo(reader, out, "Would you like to try signing in again?", true)
					if rErr != nil {
						return rErr
					}
					if !retry {
						return err
					}
				}
			}

			// Step 4: Background daemon
			svcState := serviceStateFn()
			if !skipService {
				fmt.Fprintln(out)
				fmt.Fprintln(out, "Step 4 of 4: Automatic Background Sync")
				if svcState == "active" {
					if customExecStart != "" {
						unitPath, err := serviceInstallFn(true, customExecStart)
						if err != nil {
							return fmt.Errorf("failed to update background sync service: %w", err)
						}
						fmt.Fprintf(out, "Updated and restarted background sync service (%s) with custom config.\n", unitPath)
					} else if configChanged {
						res := serviceActionFn("restart")
						if res.ExitCode != 0 {
							msg := strings.TrimSpace(res.Stderr)
							if msg == "" {
								msg = "failed to restart background sync service"
							}
							return errors.New(msg)
						}
						fmt.Fprintln(out, "Restarted background sync service to apply updated configuration.")
					} else {
						fmt.Fprintln(out, "Background sync service is already running.")
						if serviceSignalFn() {
							fmt.Fprintln(out, "Triggered an immediate sync.")
						}
					}
				} else {
					enableNow, err := promptYesNo(reader, out, "Enable and start automatic background syncing now?", true)
					if err != nil {
						return err
					}
					if enableNow {
						unitPath, err := serviceInstallFn(true, customExecStart)
						if err != nil {
							return fmt.Errorf("failed to enable background sync service: %w", err)
						}
						fmt.Fprintf(out, "Enabled and started background sync service (%s).\n", unitPath)
						svcState = "active"
					} else {
						fmt.Fprintln(out, "You can enable background syncing anytime from the iCloud Drive icon in your Omarchy bar or by running 'icloud-sync service install --enable'.")
					}
				}
			}

			fmt.Fprintln(out)
			fmt.Fprintln(out, "All set!")
			fmt.Fprintf(out, "  Apple ID:    %s\n", cfg.AppleID)
			fmt.Fprintf(out, "  Sync folder: %s\n", cfg.LocalDir)
			if svcState == "active" {
				fmt.Fprintln(out, "  Sync daemon: active (starts automatically on login)")
			} else {
				fmt.Fprintf(out, "  Sync daemon: %s\n", svcState)
			}
			fmt.Fprintln(out, "Monitor sync progress and recent files anytime from the iCloud icon in your Omarchy bar.")
			return nil
		},
	}

	cmd.Flags().StringVar(&configPath, "config", "", "Custom config path")
	cmd.Flags().BoolVar(&skipLogin, "skip-login", false, "Skip the Apple ID sign-in step")
	cmd.Flags().BoolVar(&skipService, "skip-service", false, "Skip installing/enabling the background daemon")
	return cmd
}
