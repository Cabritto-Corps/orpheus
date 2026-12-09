package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"orpheus/internal/auth"
	"orpheus/internal/config"
	"orpheus/internal/librespot"
	"orpheus/internal/spotify"
	"orpheus/internal/tui"

	"github.com/sirupsen/logrus"
	"golang.org/x/oauth2"
)

const (
	tokenRefreshTimeout = 30 * time.Second
	oauthHTTPTimeout    = 20 * time.Second
)

// version is stamped at build time with -ldflags "-X main.version=<tag>".
var version = "dev"

func main() {
	if exitCode := runCommand(os.Args[1:]); exitCode != 0 {
		os.Exit(exitCode)
	}
}

const usageText = `Usage: orpheus [command]

Commands:
  (no command)   Start the Spotify player
  librespot      Start the Spotify player
  auth login     Sign in to the Spotify Web API catalog
  check          Check local setup and Spotify API access
  help           Show this help

Options:
  -h, --help     Show this help
  -v, --version  Print the version
`

func runCommand(args []string) int {
	if len(args) == 0 {
		return runPlayerCommand()
	}
	switch args[0] {
	case "help", "-h", "--help":
		if len(args) != 1 {
			return invalidCommand("unexpected arguments after help")
		}
		printUsage(os.Stdout)
		return 0
	case "--version", "-v", "version":
		if len(args) != 1 {
			return invalidCommand("unexpected arguments after version")
		}
		fmt.Printf("orpheus %s\n", version)
		return 0
	case "librespot":
		if len(args) != 1 {
			return invalidCommand("unexpected arguments after librespot")
		}
		return runPlayerCommand()
	case "auth":
		if len(args) == 2 && args[1] == "login" {
			return runAuthLoginCommand()
		}
		if len(args) == 2 && isHelpArgument(args[1]) {
			printUsage(os.Stdout)
			return 0
		}
		return invalidCommand("unknown auth subcommand")
	case "check":
		if len(args) == 2 && isHelpArgument(args[1]) {
			printUsage(os.Stdout)
			return 0
		}
		if len(args) != 1 {
			return invalidCommand("unexpected arguments after check")
		}
		return runCheckCommand()
	default:
		if strings.HasPrefix(args[0], "-") {
			return invalidCommand("unknown option")
		}
		return invalidCommand("unknown command")
	}
}

func isHelpArgument(argument string) bool {
	return argument == "help" || argument == "-h" || argument == "--help"
}

func printUsage(destination *os.File) {
	_, _ = fmt.Fprint(destination, usageText)
}

func invalidCommand(message string) int {
	fmt.Fprintf(os.Stderr, "orpheus: %s\n\n", message)
	printUsage(os.Stderr)
	return 2
}

func runPlayerCommand() int {
	if err := runLibrespotTUI(); err != nil {
		fmt.Fprintln(os.Stderr, "orpheus: "+err.Error())
		return 1
	}
	return 0
}

func runAuthLoginCommand() int {
	cfg, err := config.LoadFromEnv()
	if err != nil {
		slog.Error("startup configuration failed", "error", err)
		return 1
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	completed, err := tui.RunAuthLogin(ctx, cfg)
	if err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintln(os.Stderr, "orpheus auth login: "+err.Error())
		return 1
	}
	if completed {
		fmt.Println("Spotify login complete. Run orpheus to start Orpheus.")
	}
	return 0
}

func runCheckCommand() int {
	cfg, err := config.LoadFromEnv()
	for _, warning := range config.Warnings() {
		fmt.Fprintf(os.Stderr, "check: config warning: %s\n", warning)
	}
	if err != nil {
		slog.Error("startup configuration failed", "error", err)
		return 1
	}

	configDir, err := config.DefaultConfigDir()
	if err != nil {
		fmt.Fprintf(os.Stderr, "check: config directory: unable to resolve: %v\n", inspectionCause(err))
		return 1
	}
	fmt.Fprintln(os.Stderr, "check: local credential files (presence does not confirm validity or playback readiness)")
	catalogCredentialPresent, err := reportCredentialPresence("catalog", "token.json", cfg.TokenPath)
	if err != nil {
		return 1
	}
	if _, err := reportCredentialPresence("playback", "state.json", filepath.Join(configDir, "state.json")); err != nil {
		return 1
	}
	if !catalogCredentialPresent {
		fmt.Fprintln(os.Stderr, "check: catalog API checks skipped; run orpheus auth login first")
		return 1
	}
	if err := cfg.ValidateForAuth(); err != nil {
		fmt.Fprintln(os.Stderr, "orpheus check: "+err.Error())
		return 1
	}
	authManager, err := auth.NewPKCEManager(cfg, auth.NewFileTokenStore(cfg.TokenPath))
	if err != nil {
		slog.Error("oauth setup failed", "error", err)
		return 1
	}
	rootCtx, rootCancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer rootCancel()
	oauthCtx := context.WithValue(rootCtx, oauth2.HTTPClient, oauthHTTPClient())
	token, err := ensureUsableTokenWithRetry(oauthCtx, authManager)
	if err != nil {
		slog.Error("failed to load token; run orpheus auth login first", "error", err)
		return 1
	}
	runCheck(oauthCtx, authManager, token, cfg)
	return 0
}

func reportCredentialPresence(kind, name, path string) (bool, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(os.Stderr, "  %s %s: missing\n", kind, name)
		return false, nil
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "  %s %s: unable to inspect: %v\n", kind, name, inspectionCause(err))
		return false, err
	}
	if !info.Mode().IsRegular() {
		fmt.Fprintf(os.Stderr, "  %s %s: not a regular file\n", kind, name)
		return false, nil
	}
	fmt.Fprintf(os.Stderr, "  %s %s: present\n", kind, name)
	return true, nil
}

func inspectionCause(err error) error {
	if pathErr, ok := errors.AsType[*os.PathError](err); ok {
		return pathErr.Err
	}
	return err
}

func oauthHTTPClient() *http.Client {
	transport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return &http.Client{Timeout: oauthHTTPTimeout}
	}
	clone := transport.Clone()
	clone.ResponseHeaderTimeout = oauthHTTPTimeout
	return &http.Client{
		Timeout:   oauthHTTPTimeout,
		Transport: clone,
	}
}

func ensureUsableTokenWithRetry(ctx context.Context, authManager *auth.Manager) (*oauth2.Token, error) {
	const maxAttempts = 2
	var lastErr error

	for attempt := range maxAttempts {
		attemptTimeout := tokenRefreshTimeout + time.Duration(attempt)*15*time.Second
		tokenCtx, cancel := context.WithTimeout(ctx, attemptTimeout)
		token, err := authManager.EnsureUsableToken(tokenCtx)
		cancel()
		if err == nil {
			return token, nil
		}
		lastErr = err
		if !isRetryableTokenRefreshError(err) || attempt+1 >= maxAttempts {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return nil, lastErr
}

func isRetryableTokenRefreshError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "timeout") || strings.Contains(msg, "tempor")
}

func runCheck(ctx context.Context, authManager *auth.Manager, token *oauth2.Token, cfg config.Config) {
	checkCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()

	baseTokenSource := authManager.TokenSource(ctx, token)
	notifyingSource := auth.NewNotifyingTokenSourceWithInitial(
		baseTokenSource,
		func(newToken *oauth2.Token) {
			if saveErr := authManager.SaveToken(newToken); saveErr != nil {
				slog.Warn("failed saving refreshed spotify token", "error", saveErr)
			}
		},
		token.AccessToken,
	)
	spotifyClient := spotify.NewClient(checkCtx, notifyingSource)
	svc := spotify.NewService(spotifyClient, spotify.Options{
		ItemsHTTPClient: spotify.NewItemsHTTPClient(notifyingSource),
	})

	report := func(name string, err error) {
		if err != nil {
			status, ok := spotify.HTTPStatusFromError(err)
			if ok {
				fmt.Fprintf(os.Stderr, "  %s: FAIL HTTP %d — %s\n", name, status, err.Error())
			} else {
				fmt.Fprintf(os.Stderr, "  %s: FAIL — %s\n", name, err.Error())
			}
			return
		}
		fmt.Fprintf(os.Stderr, "  %s: ok\n", name)
	}

	fmt.Fprintf(os.Stderr, "check: auth token loaded, scopes include playlist-read-private and playlist-read-collaborative\n")
	fmt.Fprintf(os.Stderr, "check: running API requests (same order as TUI)...\n\n")

	userID, err := svc.CurrentUserID(checkCtx)
	report("CurrentUser", err)
	if err != nil {
		return
	}
	fmt.Fprintf(os.Stderr, "  current user id: %s\n\n", userID)

	playlistPage, err := svc.ListUserPlaylistsPage(checkCtx, 0, 5)
	report("CurrentUsersPlaylists(limit=5)", err)
	if err != nil {
		return
	}
	if len(playlistPage.Items) == 0 {
		fmt.Fprintf(os.Stderr, "  no playlists to test; create or follow a playlist and run check again\n")
		return
	}
	firstPl := playlistPage.Items[0]
	fmt.Fprintf(os.Stderr, "  playlists: %d (testing first: %q id=%s owner=%s)\n\n", len(playlistPage.Items), firstPl.Name, firstPl.ID, firstPl.OwnerID)

	tracksPage, err := svc.ListPlaylistItemsPage(checkCtx, firstPl.ID, 0, 1)
	report("GetPlaylistItems(playlist, limit=1)", err)
	if err != nil {
		code, _ := spotify.HTTPStatusFromError(err)
		if code == 403 {
			if firstPl.OwnerID == userID {
				fmt.Fprintf(os.Stderr, "  (403 on owned playlist: token may lack playlist-read-private scope — run orpheus auth login to re-grant)\n")
			} else {
				fmt.Fprintf(os.Stderr, "  (403 = not owner/collaborator for this playlist; playback still works, TUI treats this as optional)\n")
			}
		}
		fmt.Fprintf(os.Stderr, "\n")
	} else {
		fmt.Fprintf(os.Stderr, "  track count first page: %d\n\n", len(tracksPage.ItemIDs))
	}

	status, err := svc.Status(checkCtx)
	report("PlayerState (Status)", err)
	if err != nil {
		if errors.Is(err, spotify.ErrNoActiveTrack) {
			fmt.Fprintf(os.Stderr, "  (no active track is normal if nothing is playing)\n")
		}
		fmt.Fprintf(os.Stderr, "\n")
	} else if status != nil {
		fmt.Fprintf(os.Stderr, "  device: %s playing: %t\n\n", status.DeviceName, status.Playing)
	}

	queue, err := svc.GetQueue(checkCtx)
	report("GetQueue", err)
	if err != nil {
		statusCode, _ := spotify.HTTPStatusFromError(err)
		if statusCode == 403 {
			fmt.Fprintf(os.Stderr, "  (403 = queue not available for this device/account; optional in TUI)\n")
		}
		fmt.Fprintf(os.Stderr, "\n")
	} else {
		fmt.Fprintf(os.Stderr, "  queue length: %d\n\n", len(queue))
	}

	fmt.Fprintf(os.Stderr, "check: done\n")
}

func runLibrespotTUI() (err error) {
	configDir, err := config.DefaultConfigDir()
	if err != nil {
		return fmt.Errorf("config dir: %w", err)
	}

	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return fmt.Errorf("config dir: %w", err)
	}

	cfg, cfgErr := config.LoadFromEnv()
	if cfgErr != nil {
		slog.Warn("spotify config not fully loaded", "error", cfgErr)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	// Complete Web API setup before starting the player. When the Client ID is
	// missing, RunAuthLogin guides the user through setup and OAuth, then the
	// app continues with the newly persisted config and token in this process.
	if cfgErr == nil {
		needsWebLogin := strings.TrimSpace(cfg.SpotifyClientID) == ""
		if !needsWebLogin {
			if authMgr, authErr := auth.NewPKCEManager(cfg, auth.NewFileTokenStore(cfg.TokenPath)); authErr != nil {
				return fmt.Errorf("spotify auth setup: %w", authErr)
			} else if token, tokenErr := authMgr.LoadToken(); tokenErr != nil || token == nil {
				needsWebLogin = true
			} else {
				tokenCtx := context.WithValue(ctx, oauth2.HTTPClient, oauthHTTPClient())
				if _, refreshErr := ensureUsableTokenWithRetry(tokenCtx, authMgr); requiresSpotifyReauth(refreshErr) {
					needsWebLogin = true
					slog.Info("Spotify Web API token needs authorization; starting sign-in")
				}
			}
		}
		if needsWebLogin {
			completed, loginErr := tui.RunAuthLogin(ctx, cfg)
			if loginErr != nil {
				if errors.Is(loginErr, context.Canceled) {
					return nil
				}
				return fmt.Errorf("spotify sign-in: %w", loginErr)
			}
			if !completed {
				return nil
			}
			cfg, cfgErr = config.LoadFromEnv()
			if cfgErr != nil {
				return fmt.Errorf("reload Spotify configuration: %w", cfgErr)
			}
		}
	}

	logPath := os.Getenv("ORPHEUS_LOG_FILE")
	if logPath == "" {
		logPath = cfg.LogFile
	}
	if logPath == "" {
		logPath = filepath.Join(configDir, "orpheus.log")
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open log file: %w", err)
	}
	defer func() {
		if err != nil {
			slog.Error("tui failed", "error", err)
		}
		_ = logFile.Sync()
		_ = logFile.Close()
	}()
	slog.SetDefault(slog.New(slog.NewTextHandler(logFile, &slog.HandlerOptions{Level: slog.LevelDebug})))
	log := logrus.New()
	log.SetLevel(logrus.InfoLevel)
	log.SetOutput(logFile)
	log.SetFormatter(&logrus.TextFormatter{DisableColors: true})
	logger := &librespot.LogrusAdapter{Log: logrus.NewEntry(log)}
	log.SetReportCaller(false)

	var librespotCfg *librespot.Config
	if cfgErr == nil {
		librespotCfg = buildLibrespotConfig(cfg)
	} else {
		librespotCfg = librespot.DefaultConfig()
	}

	playbackStateCh := make(chan *librespot.PlaybackStateUpdate, 32)
	tuiCmdCh := make(chan librespot.TUICommand, 8)

	tuiCfg := config.Config{
		Theme:             cfg.Theme,
		SettingsPath:      cfg.SettingsPath,
		SpotifyClientID:   cfg.SpotifyClientID,
		RedirectURI:       cfg.RedirectURI,
		Scopes:            cfg.Scopes,
		DeviceName:        librespotCfg.DeviceName,
		TokenPath:         cfg.TokenPath,
		NerdFonts:         cfg.NerdFonts,
		OnSongChange:      cfg.OnSongChange,
		LogFile:           cfg.LogFile,
		ThemePath:         cfg.ThemePath,
		KeysPath:          cfg.KeysPath,
		EnvPath:           cfg.EnvPath,
		Crossfade:         cfg.Crossfade,
		CrossfadeSeconds:  cfg.CrossfadeSeconds,
		AudioCacheEnabled: cfg.AudioCacheEnabled,
		AudioCacheSizeMB:  cfg.AudioCacheSizeMB,
		AudioCacheDir:     cfg.AudioCacheDir,
	}

	var catalog spotify.PlaylistCatalog
	if cfgErr != nil {
		slog.Warn("spotify config not available, using librespot catalog", "error", cfgErr)
	} else if authMgr, authErr := auth.NewPKCEManager(cfg, auth.NewFileTokenStore(cfg.TokenPath)); authErr != nil {
		slog.Warn("spotify auth init failed, using librespot catalog", "error", authErr)
	} else if token, tokenErr := authMgr.LoadToken(); tokenErr != nil || token == nil {
		slog.Info("no spotify token found, using librespot catalog")
		slog.Warn("library browsing limited to the session's Web API proxy; run 'orpheus auth login' to browse your full library")
	} else {
		oauthCtx := context.WithValue(ctx, oauth2.HTTPClient, oauthHTTPClient())
		baseTS := authMgr.TokenSource(oauthCtx, token)
		ts := auth.NewPersistingTokenSource(baseTS, authMgr.SaveToken, func(saveErr error) {
			slog.Warn("failed saving refreshed spotify token", "error", auth.RedactTokenError(saveErr, token.AccessToken, token.RefreshToken))
		}, token.AccessToken)
		spotifyClient := spotify.NewClient(oauthCtx, ts)
		catalog = spotify.NewService(spotifyClient, spotify.Options{
			ItemsHTTPClient: spotify.NewItemsHTTPClient(ts),
		})
	}
	if catalog == nil {
		slog.Info("waiting for the player session to supply the browsing catalog")
	}
	handle, err := tui.Start(ctx, catalog, tuiCfg, tuiCmdCh, playbackStateCh)
	if err != nil {
		return err
	}
	logger.OnAuthRequired = func(url string) {
		handle.Program.Send(tui.AuthLoginRequired(url))
	}

	supervisor := &backendSupervisor{}
	sessionCtx, stopSessionSetup := context.WithCancel(ctx)
	defer stopSessionSetup()
	startPlayerSession(sessionCtx, logger, configDir, connectPlayerSession,
		func(sessionCtx context.Context, sess playerSession) (playerBackend, error) {
			return attachPlayerBackend(sessionCtx, logger, librespotCfg, playbackStateCh, tuiCmdCh, sess, catalog)
		},
		supervisor.register,
		handle.Program.Send,
	)
	err = handle.Wait()
	supervisor.shutdown()
	stopSessionSetup()
	cancel()
	if err != nil {
		return err
	}
	return nil
}

func buildLibrespotConfig(cfg config.Config) *librespot.Config {
	librespotCfg := librespot.DefaultConfig()
	if cfg.DeviceName != "" {
		librespotCfg.DeviceName = cfg.DeviceName
	}
	if cfg.AudioBitrate != 0 {
		librespotCfg.Bitrate = cfg.AudioBitrate
	}
	if cfg.AudioBackend != "" {
		librespotCfg.AudioBackend = cfg.AudioBackend
	}
	if cfg.AudioDevice != "" {
		librespotCfg.AudioDevice = cfg.AudioDevice
	}
	librespotCfg.DisableAutoplay = cfg.DisableAutoplay
	librespotCfg.NormalisationEnabled = cfg.AudioNormalisationEnabled
	librespotCfg.NormalisationUseAlbumGain = cfg.AudioNormalisationUseAlbumGain
	librespotCfg.NormalisationPregain = cfg.AudioNormalisationPregain
	librespotCfg.AudioCacheEnabled = cfg.AudioCacheEnabled
	librespotCfg.AudioCacheSizeMB = cfg.AudioCacheSizeMB
	librespotCfg.AudioCacheDir = cfg.AudioCacheDir
	if cfg.Crossfade && cfg.CrossfadeSeconds > 0 {
		librespotCfg.CrossfadeSeconds = cfg.CrossfadeSeconds
	}
	return librespotCfg
}

func requiresSpotifyReauth(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "invalid_grant") ||
		strings.Contains(message, "invalid_token") ||
		strings.Contains(message, "token expired and refresh token is not set")
}
