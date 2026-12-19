package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptrace"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/colespringer/waxtap/v3"
	"github.com/colespringer/waxtap/v3/internal/httpx"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// cacheSubdir is the WaxTap subdirectory under the user cache dir.
const cacheSubdir = "waxtap"

// Default per-operation timeouts. They bound extraction, resolving, and retry
// waits without putting a deadline on an entire large download.
const (
	defaultExtractionTimeout = 45 * time.Second
	defaultResolveTimeout    = 30 * time.Second
	// Sized for WaxSeal's documented first call after a relaunch: launch,
	// attestation, and a streaming proof (10 to 30 s), then the page play a
	// context or a video's stream token costs, with room for one honoured
	// Retry-After.
	defaultWebContextTimeout = 60 * time.Second
	// defaultSidecarTimeout bounds each individual sidecar request inside that.
	// Unlike the other timeout keys, 0 selects this default rather than "no
	// deadline": an unbounded sidecar request has nothing to offer, since the
	// handoff and extraction budgets already bound the call, and the one retry
	// needs a bound to be reached at all.
	defaultSidecarTimeout      = 60 * time.Second
	defaultSponsorBlockTimeout = 10 * time.Second
	// defaultStallTimeout bounds the wait for the next byte of a transfer, not
	// the transfer, so it is sized for a connection that has gone quiet rather
	// than for the slowest link a download may run over. It matches the
	// library default; 0 selects it, since a transfer with no stall bound hangs
	// for as long as the connection does.
	defaultStallTimeout = 30 * time.Second
)

// appConfig holds resolved configuration after merging flags, environment, and
// the optional JSON file. It is the single input used to build waxtap.Options.
type appConfig struct {
	json    bool
	quiet   bool
	verbose bool

	cacheDir string
	noCache  bool
	tempDir  string

	proxy    string
	insecure bool

	perHostQPS float64
	cooldown   time.Duration
	hl, gl     string

	procs            int
	chunks           int
	downloads        int
	sbBaseURL        string
	profileOverride  string
	chromeMajor      int
	potokenURL       string
	playerContextURL string
	client           string
	sessionURL       string
	visitorData      string
	cookiesPath      string
	apiKey           string

	channels string // default channel layout for download/transcode/cut
	downmix  bool   // default --downmix

	extractionTimeout time.Duration
	resolveTimeout    time.Duration
	webContextTimeout time.Duration
	sidecarTimeout    time.Duration
	// sidecarTimeoutSet records that sidecarTimeout was configured rather than
	// defaulted, since doctor's ping keeps its own longer default otherwise.
	sidecarTimeoutSet bool
	// sidecars caches the providers sidecarProviders built, so options and
	// doctor share one set. sidecarsBuilt distinguishes "none configured" from
	// "not built yet".
	sidecars            sidecarProviders
	sidecarsBuilt       bool
	sponsorBlockTimeout time.Duration
	stallTimeout        time.Duration
}

// fileConfig mirrors the JSON config file. Pointer fields distinguish an absent
// key from a zero value, so a file does not override defaults it does not mention.
type fileConfig struct {
	CacheDir            *string  `json:"cacheDir"`
	NoCache             *bool    `json:"noCache"`
	TempDir             *string  `json:"tempDir"`
	Proxy               *string  `json:"proxy"`
	Insecure            *bool    `json:"insecure"`
	PerHostQPS          *float64 `json:"perHostQPS"`
	CooldownSec         *float64 `json:"cooldownSeconds"`
	HL                  *string  `json:"hl"`
	GL                  *string  `json:"gl"`
	Procs               *int     `json:"procs"`
	Chunks              *int     `json:"chunkParallelism"`
	Downloads           *int     `json:"downloadConcurrency"`
	SponsorBlockBaseURL *string  `json:"sponsorBlockBaseURL"`
	ProfileOverridePath *string  `json:"profileOverridePath"`
	ChromeMajor         *int     `json:"chromeMajor"`
	POTokenURL          *string  `json:"poTokenURL"`
	PlayerContextURL    *string  `json:"playerContextURL"`
	Client              *string  `json:"client"`
	SessionURL          *string  `json:"sessionURL"`
	VisitorData         *string  `json:"visitorData"`
	CookiesPath         *string  `json:"cookies"`
	APIKey              *string  `json:"apiKey"`
	Channels            *string  `json:"channels"`
	Downmix             *bool    `json:"downmix"`

	ExtractionTimeoutSec   *float64 `json:"extractionTimeoutSeconds"`
	ResolveTimeoutSec      *float64 `json:"resolveTimeoutSeconds"`
	WebContextTimeoutSec   *float64 `json:"webContextTimeoutSeconds"`
	SidecarTimeoutSec      *float64 `json:"sidecarTimeoutSeconds"`
	SponsorBlockTimeoutSec *float64 `json:"sponsorBlockTimeoutSeconds"`
	StallTimeoutSec        *float64 `json:"stallTimeoutSeconds"`

	// ChunkTimeoutSec is the retired whole-chunk deadline. It is still decoded
	// so a config that sets it is refused with the replacement named, instead
	// of failing as an unknown key or, from the environment, being ignored.
	ChunkTimeoutSec *float64 `json:"chunkTimeoutSeconds"`
}

// loadConfig resolves configuration with precedence: an explicit flag wins, then
// a WAXTAP_* environment variable, then the JSON config file, then a built-in
// default.
func loadConfig(cmd *cobra.Command) (*appConfig, error) {
	flags := cmd.Flags()
	// --quiet and --verbose ask for opposite things and the consumers do not agree
	// on which one wins: newLogger lets verbose raise the level, the progress
	// reporter looks only at quiet, and download's list heartbeat wants neither
	// set. Picking a winner here would only move the disagreement, so the pair is
	// a usage error. This is the Changed question rejectChangedFlags asks, not the
	// resolved value: neither flag has a config or environment layer, so an
	// explicit pair on one command line is the only way to reach it.
	//
	// version and exit-codes never reach loadConfig at all, so the pair stays inert
	// there. That is not a hole: each prints one fixed document that neither flag
	// shapes (they read only --json), so there is nothing to contradict. cache
	// calls loadConfig directly for its directory, so it is covered like the
	// commands that go through setup.
	if flags.Changed("quiet") && flags.Changed("verbose") {
		return nil, usagef("--quiet and --verbose are mutually exclusive")
	}
	fc, err := readConfigFile(cmd)
	if err != nil {
		return nil, err
	}
	ec, err := envOverlay()
	if err != nil {
		return nil, err
	}

	str := func(name string, file, env *string, def string) string {
		return coalesceString(def, file, env, flagPtr(flags, name))
	}
	boolean := func(name string, file, env *bool, def bool) bool {
		return coalesceBool(def, file, env, flagBoolPtr(flags, name))
	}

	of := outputFlags(cmd)
	a := &appConfig{
		json:    of.json,
		quiet:   of.quiet,
		verbose: of.verbose,

		cacheDir: str("cache-dir", fc.CacheDir, ec.CacheDir, ""),
		noCache:  boolean("no-cache", fc.NoCache, ec.NoCache, false),
		tempDir:  str("temp-dir", fc.TempDir, ec.TempDir, ""),

		proxy:    str("proxy", fc.Proxy, ec.Proxy, ""),
		insecure: boolean("insecure", fc.Insecure, ec.Insecure, false),

		perHostQPS: coalesceFloat(0, fc.PerHostQPS, ec.PerHostQPS, flagFloatPtr(flags, "qps")),
		cooldown:   coalesceDuration(0, fc.CooldownSec, ec.CooldownSec, flagDurationPtr(flags, "cooldown")),
		hl:         str("hl", fc.HL, ec.HL, ""),
		gl:         str("gl", fc.GL, ec.GL, ""),

		procs:            coalesceInt(0, fc.Procs, ec.Procs, nil),
		chunks:           coalesceInt(0, fc.Chunks, ec.Chunks, nil),
		downloads:        coalesceInt(0, fc.Downloads, ec.Downloads, nil),
		sbBaseURL:        str("sponsorblock-url", fc.SponsorBlockBaseURL, ec.SponsorBlockBaseURL, ""),
		profileOverride:  str("profile-override", fc.ProfileOverridePath, ec.ProfileOverridePath, ""),
		chromeMajor:      coalesceInt(0, fc.ChromeMajor, ec.ChromeMajor, flagIntPtr(flags, "chrome-major")),
		potokenURL:       str("potoken-url", fc.POTokenURL, ec.POTokenURL, ""),
		playerContextURL: str("player-context-url", fc.PlayerContextURL, ec.PlayerContextURL, ""),
		client:           str("client", fc.Client, ec.Client, ""),
		sessionURL:       str("session-url", fc.SessionURL, ec.SessionURL, ""),
		visitorData:      str("visitor-data", fc.VisitorData, ec.VisitorData, ""),
		cookiesPath:      str("cookies", fc.CookiesPath, ec.CookiesPath, ""),
		apiKey:           str("api-key", fc.APIKey, ec.APIKey, ""),

		// These are command flags, so configuration applies only when the
		// corresponding flag is unset.
		channels: coalesceString("", fc.Channels, ec.Channels),
		downmix:  coalesceBool(false, fc.Downmix, ec.Downmix),

		extractionTimeout:   coalesceDuration(defaultExtractionTimeout, fc.ExtractionTimeoutSec, ec.ExtractionTimeoutSec),
		resolveTimeout:      coalesceDuration(defaultResolveTimeout, fc.ResolveTimeoutSec, ec.ResolveTimeoutSec),
		webContextTimeout:   coalesceDuration(defaultWebContextTimeout, fc.WebContextTimeoutSec, ec.WebContextTimeoutSec),
		sidecarTimeout:      coalesceDuration(defaultSidecarTimeout, fc.SidecarTimeoutSec, ec.SidecarTimeoutSec),
		sidecarTimeoutSet:   fc.SidecarTimeoutSec != nil || ec.SidecarTimeoutSec != nil,
		sponsorBlockTimeout: coalesceDuration(defaultSponsorBlockTimeout, fc.SponsorBlockTimeoutSec, ec.SponsorBlockTimeoutSec),
		stallTimeout:        coalesceDuration(defaultStallTimeout, fc.StallTimeoutSec, ec.StallTimeoutSec),
	}
	if err := validateLocale(a.hl, a.gl); err != nil {
		return nil, err
	}
	return a, nil
}

// hlPattern and glPattern validate the locale forms accepted by YouTube: a
// BCP-47-style language tag for hl and a two-letter region for gl. They validate
// syntax only and intentionally do not maintain an ISO code list.
var (
	hlPattern = regexp.MustCompile(`^[A-Za-z]{2,3}(-[A-Za-z0-9]{2,8})*$`)
	glPattern = regexp.MustCompile(`^[A-Za-z]{2}$`)
)

// validateLocale checks the resolved --hl and --gl values. Empty values are
// valid because the YouTube client applies its own defaults.
func validateLocale(hl, gl string) error {
	if hl != "" && !hlPattern.MatchString(hl) {
		return usagef("invalid --hl %q (want a language code like en or pt-BR)", hl)
	}
	if gl != "" && !glPattern.MatchString(gl) {
		return usagef("invalid --gl %q (want a two-letter region code like US)", gl)
	}
	return nil
}

// readConfigFile loads the JSON config file: the --config flag, then
// WAXTAP_CONFIG, then config.json in the user config dir. Only the default
// location is optional: a file the user named, by either --config or
// WAXTAP_CONFIG, must exist, since a typo there silently runs on built-in
// defaults and the run looks like the config had no effect.
func readConfigFile(cmd *cobra.Command) (fileConfig, error) {
	var fc fileConfig
	path, _ := cmd.Flags().GetString("config")
	named := cmd.Flags().Changed("config")
	from := "--config"
	if path == "" {
		if env := os.Getenv("WAXTAP_CONFIG"); env != "" {
			path, named, from = env, true, "WAXTAP_CONFIG"
		} else if dir, err := os.UserConfigDir(); err == nil {
			path = filepath.Join(dir, cacheSubdir, "config.json")
		}
	}
	if path == "" {
		return fc, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) && !named {
			return fc, nil // the default location is absent; use defaults
		}
		if named {
			return fc, usagef("read config %s (from %s): %v", path, from, err)
		}
		return fc, usagef("read config %s: %v", path, err)
	}
	// Treat misspelled keys as configuration errors, matching the environment
	// overlay's strict parsing.
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&fc); err != nil {
		// json.UnmarshalTypeError exposes the JSON value kind. Use that instead of
		// the default message, which includes internal Go type names.
		if uterr, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
			if uterr.Field == "" {
				return fc, usagef("parse config %s: expected a JSON object, got %s", path, uterr.Value)
			}
			return fc, usagef("parse config %s: field %q has the wrong type (got %s)", path, uterr.Field, uterr.Value)
		}
		return fc, usagef("parse config %s: %v", path, err)
	}
	// Reject content after the first JSON object. Trailing whitespace is allowed.
	if dec.More() {
		return fc, usagef("parse config %s: unexpected trailing data after the JSON object", path)
	}
	if err := validateConfigNumbers(&fc, jsonKeyLabel); err != nil {
		return fc, usagef("parse config %s: %v", path, err)
	}
	return fc, nil
}

// validateConfigNumbers rejects negative (and non-finite) values for the numeric
// settings the consumers otherwise silently default. A run configured with -1
// looks configured and behaves as if it were not, which is the worst of both.
// Zero stays allowed: it is how a caller asks for the built-in default.
//
// label names the setting in the caller's vocabulary: the JSON key for the file
// layer, the environment variable for the env layer. The env layer passes the
// variable it actually read, so the deprecated procs alias names itself.
func validateConfigNumbers(fc *fileConfig, label func(jsonKey, envVar string) string) error {
	var errs []error
	checkInt := func(v *int, jsonKey, envVar string) {
		if v != nil && *v < 0 {
			errs = append(errs, fmt.Errorf("%q must be >= 0 (got %d)", label(jsonKey, envVar), *v))
		}
	}
	checkFloat := func(v *float64, jsonKey, envVar string) {
		if v == nil {
			return
		}
		if math.IsNaN(*v) || math.IsInf(*v, 0) {
			errs = append(errs, fmt.Errorf("%q must be a finite value >= 0 (got %v)", label(jsonKey, envVar), *v))
			return
		}
		if *v < 0 {
			errs = append(errs, fmt.Errorf("%q must be >= 0 (got %v)", label(jsonKey, envVar), *v))
		}
	}
	// procs is deliberately absent: a negative value there is documented API
	// ("disables the limit", Options.Concurrency.Procs), and config/env is its
	// only route.
	checkInt(fc.Chunks, "chunkParallelism", "WAXTAP_CHUNKS")
	checkInt(fc.Downloads, "downloadConcurrency", "WAXTAP_DOWNLOAD_CONCURRENCY")
	// Cooldown's negative case is re-checked by waxtap.New, but its non-finite
	// case is not: +Inf seconds converts to a huge positive Duration the
	// negative check accepts, and NaN converts to a garbage negative that gets
	// an unreadable message. Both layers reject it here with the setting named.
	checkFloat(fc.CooldownSec, "cooldownSeconds", "WAXTAP_COOLDOWN")
	checkFloat(fc.ExtractionTimeoutSec, "extractionTimeoutSeconds", "WAXTAP_EXTRACTION_TIMEOUT")
	checkFloat(fc.ResolveTimeoutSec, "resolveTimeoutSeconds", "WAXTAP_RESOLVE_TIMEOUT")
	checkFloat(fc.WebContextTimeoutSec, "webContextTimeoutSeconds", "WAXTAP_WEB_CONTEXT_TIMEOUT")
	checkFloat(fc.SidecarTimeoutSec, "sidecarTimeoutSeconds", "WAXTAP_SIDECAR_TIMEOUT")
	checkFloat(fc.SponsorBlockTimeoutSec, "sponsorBlockTimeoutSeconds", "WAXTAP_SPONSORBLOCK_TIMEOUT")
	checkFloat(fc.StallTimeoutSec, "stallTimeoutSeconds", "WAXTAP_STALL_TIMEOUT")
	// The retired whole-chunk deadline is refused rather than read as the stall
	// timeout: the two are on different scales, so a value tuned for one is
	// wrong for the other.
	if fc.ChunkTimeoutSec != nil {
		errs = append(errs, fmt.Errorf("%q is no longer read; set %q, which bounds the wait for the next byte rather than a whole chunk",
			label("chunkTimeoutSeconds", "WAXTAP_CHUNK_TIMEOUT"), label("stallTimeoutSeconds", "WAXTAP_STALL_TIMEOUT")))
	}
	return errors.Join(errs...)
}

// jsonKeyLabel and envVarLabel are the two vocabularies validateConfigNumbers
// reports in.
func jsonKeyLabel(jsonKey, _ string) string { return jsonKey }
func envVarLabel(_, envVar string) string   { return envVar }

// envOverlay reads WAXTAP_* environment variables into a fileConfig-shaped
// overlay. Malformed numeric/boolean values are reported rather than silently
// ignored, so a typo surfaces.
func envOverlay() (fileConfig, error) {
	var ec fileConfig
	var errs []error
	getStr := func(key string) *string {
		if v, ok := os.LookupEnv(key); ok {
			return &v
		}
		return nil
	}
	getBool := func(key string) *bool {
		v, ok := os.LookupEnv(key)
		if !ok {
			return nil
		}
		b, err := strconv.ParseBool(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", key, err))
			return nil
		}
		return &b
	}
	getFloat := func(key string) *float64 {
		v, ok := os.LookupEnv(key)
		if !ok {
			return nil
		}
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", key, err))
			return nil
		}
		return &f
	}
	getInt := func(key string) *int {
		v, ok := os.LookupEnv(key)
		if !ok {
			return nil
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", key, err))
			return nil
		}
		return &n
	}

	ec.CacheDir = getStr("WAXTAP_CACHE_DIR")
	ec.NoCache = getBool("WAXTAP_NO_CACHE")
	ec.TempDir = getStr("WAXTAP_TEMP_DIR")
	ec.Proxy = getStr("WAXTAP_PROXY")
	ec.Insecure = getBool("WAXTAP_INSECURE")
	ec.PerHostQPS = getFloat("WAXTAP_QPS")
	ec.CooldownSec = getFloat("WAXTAP_COOLDOWN")
	ec.HL = getStr("WAXTAP_HL")
	ec.GL = getStr("WAXTAP_GL")
	// WAXTAP_PROCS bounds concurrent audio operations; WAXTAP_FFMPEG_PROCS is a
	// deprecated alias kept for compatibility.
	if ec.Procs = getInt("WAXTAP_PROCS"); ec.Procs == nil {
		ec.Procs = getInt("WAXTAP_FFMPEG_PROCS")
	}
	ec.Chunks = getInt("WAXTAP_CHUNKS")
	ec.Downloads = getInt("WAXTAP_DOWNLOAD_CONCURRENCY")
	ec.SponsorBlockBaseURL = getStr("WAXTAP_SPONSORBLOCK_BASE_URL")
	ec.ProfileOverridePath = getStr("WAXTAP_PROFILE_OVERRIDE")
	ec.ChromeMajor = getInt("WAXTAP_CHROME_MAJOR")
	ec.POTokenURL = getStr("WAXTAP_POTOKEN_URL")
	ec.PlayerContextURL = getStr("WAXTAP_PLAYER_CONTEXT_URL")
	ec.Client = getStr("WAXTAP_CLIENT")
	ec.SessionURL = getStr("WAXTAP_SESSION_URL")
	ec.VisitorData = getStr("WAXTAP_VISITOR_DATA")
	ec.CookiesPath = getStr("WAXTAP_COOKIES")
	ec.APIKey = getStr("WAXTAP_API_KEY")
	ec.Channels = getStr("WAXTAP_CHANNELS")
	ec.Downmix = getBool("WAXTAP_DOWNMIX")
	ec.ExtractionTimeoutSec = getFloat("WAXTAP_EXTRACTION_TIMEOUT")
	ec.ResolveTimeoutSec = getFloat("WAXTAP_RESOLVE_TIMEOUT")
	ec.WebContextTimeoutSec = getFloat("WAXTAP_WEB_CONTEXT_TIMEOUT")
	ec.SidecarTimeoutSec = getFloat("WAXTAP_SIDECAR_TIMEOUT")
	ec.SponsorBlockTimeoutSec = getFloat("WAXTAP_SPONSORBLOCK_TIMEOUT")
	ec.StallTimeoutSec = getFloat("WAXTAP_STALL_TIMEOUT")
	ec.ChunkTimeoutSec = getFloat("WAXTAP_CHUNK_TIMEOUT") // retired; validation names the replacement

	if verr := validateConfigNumbers(&ec, envVarLabel); verr != nil {
		errs = append(errs, verr)
	}
	if len(errs) > 0 {
		return ec, usagef("invalid environment configuration: %v", errors.Join(errs...))
	}
	return ec, nil
}

// resolveChannelsFlag returns the explicit --channels value when set, otherwise
// the configured default or the command's built-in default.
func resolveChannelsFlag(cmd *cobra.Command, cfg *appConfig, channels string) string {
	if !cmd.Flags().Changed("channels") && cfg.channels != "" {
		return cfg.channels
	}
	return channels
}

// effectiveDownmix returns the downmix setting in force: the explicit --downmix
// flag, or the configured default when the flag is unset. validateLocalSourceFlags
// asks the same question resolveChannels answers, so both read it here rather
// than each deciding for itself.
func effectiveDownmix(cmd *cobra.Command, cfg *appConfig, downmix bool) bool {
	if !cmd.Flags().Changed("downmix") && cfg.downmix {
		return true
	}
	return downmix
}

// resolveChannels returns and validates the effective channel layout and
// downmix setting for a processing command.
func resolveChannels(cmd *cobra.Command, cfg *appConfig, channels string, downmix bool) (waxtap.ChannelLayout, bool, error) {
	return channelsAndDownmix(resolveChannelsFlag(cmd, cfg, channels), effectiveDownmix(cmd, cfg, downmix))
}

// downmixFields is what a ProcessSpec should carry for a resolved layout: the
// layout only when a fold is actually asked for. Channels without Downmix is
// inert (the pipeline folds nothing without it) and is refused by
// ValidateProcessSpec, so a command that is not folding must not send it.
func downmixFields(layout waxtap.ChannelLayout, doDownmix bool) (waxtap.ChannelLayout, bool) {
	if !doDownmix {
		return waxtap.LayoutAny, false
	}
	return layout, true
}

// resolvedCacheDir returns the effective on-disk cache directory: the configured
// path, or os.UserCacheDir()/waxtap when unset.
func (a *appConfig) resolvedCacheDir() (string, error) {
	if a.cacheDir != "" {
		return a.cacheDir, nil
	}
	base, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("locate user cache dir: %w", err)
	}
	return filepath.Join(base, cacheSubdir), nil
}

// options builds waxtap.Options from the resolved config and a logger.
func (a *appConfig) options(log *slog.Logger) (waxtap.Options, error) {
	hc, err := a.httpClient()
	if err != nil {
		return waxtap.Options{}, err
	}
	sc, err := a.sidecarProviders()
	if err != nil {
		return waxtap.Options{}, err
	}

	// External session adoption: a pull-based --session-url provider, or a static
	// --visitor-data (+ optional --cookies) session. New enforces the uniform-chain
	// requirement and the Session/SessionProvider exclusivity.
	session, sessionProvider, err := a.externalSession(sc)
	if err != nil {
		return waxtap.Options{}, err
	}

	return waxtap.Options{
		HTTPClient:            hc,
		Logger:                log,
		Locale:                waxtap.Locale{HL: a.hl, GL: a.gl},
		CacheDir:              a.cacheDir,
		DisableDiskCache:      a.noCache,
		TempDir:               a.tempDir,
		ProfileOverridePath:   a.profileOverride,
		ChromeMajor:           a.chromeMajor,
		POTokenProvider:       sc.token,
		PlayerContextProvider: sc.context,
		Client:                a.client,
		Session:               session,
		SessionProvider:       sessionProvider,
		Concurrency: waxtap.Concurrency{
			Downloads: a.downloads,
			Chunks:    a.chunks,
			Procs:     a.procs,
		},
		Timeouts: waxtap.Timeouts{
			Extraction:   a.extractionTimeout,
			Resolve:      a.resolveTimeout,
			WebContext:   a.webContextTimeout,
			SponsorBlock: a.sponsorBlockTimeout,
			Stall:        a.stallTimeout,
		},
		Retry: waxtap.RetryPolicy{
			MaxRetries:   3,
			BaseBackoff:  500 * time.Millisecond,
			MaxBackoff:   10 * time.Second,
			MaxRetryWait: 60 * time.Second,
		},
		Politeness:   waxtap.Politeness{PerHostQPS: a.perHostQPS, Cooldown: a.cooldown},
		SponsorBlock: waxtap.SponsorBlockOptions{BaseURL: a.sbBaseURL},
	}, nil
}

// sidecarProviders holds the providers a run's sidecar URLs built, so doctor can
// probe the same objects the download uses. Nil fields are unconfigured.
type sidecarProviders struct {
	token   waxtap.POTokenProvider
	context waxtap.PlayerContextProvider
	session waxtap.POTokenSessionProvider
	// ping asks the daemon behind the sidecars for its health, WaxSeal's
	// GET /ping?strict=true, ahead of the probes that would pay for a proof.
	// One daemon gets one question: it goes to the most WaxSeal-specific URL
	// configured (session, else player-context, else PO-token), since the
	// three are documented as one host, and a token server that is not WaxSeal
	// is what the token probe checks. Nil when no sidecar is configured.
	// pingVia names that sidecar, so the ping's entry says which URL it went
	// to the way the other entries' names do.
	ping    func(context.Context) (waxtap.SidecarHealth, error)
	pingVia string
	// webStream reports a run forced onto a WEB-family client, whose stream
	// mints a GVS token for the video (web_embedded through the WEB watch page
	// it falls back to): the mint doctor's token probe asks for.
	webStream bool
}

// sidecarProviders builds every configured sidecar provider once. Each gets its
// own dedicated client, never the run's HTTP client, so sidecar traffic is never
// proxied through --proxy/--insecure and the token mint shares egress with the
// stream.
func (a *appConfig) sidecarProviders() (sidecarProviders, error) {
	// Built once per run: doctor probes the objects the download uses, and each
	// provider owns a dedicated client, so a second set would mean a second pool.
	if a.sidecarsBuilt {
		return a.sidecars, nil
	}
	var sc sidecarProviders

	// A configured PO-token URL enables WEB/GVS tokens.
	if a.potokenURL != "" {
		p, err := waxtap.NewSidecarPOTokenProvider(a.potokenURL, waxtap.WithSidecarAPIKey(a.apiKey), waxtap.WithSidecarTimeout(a.sidecarTimeout))
		if err != nil {
			return sidecarProviders{}, usagef("invalid --potoken-url %q: %v", a.potokenURL, err)
		}
		sc.token = p
	}

	// The attested WEB /player-context path streams full WEB audio Go-side with
	// the context's own token. It mints one through the token provider when a
	// context carries none or YouTube rejects it, so it requires one alongside.
	if a.playerContextURL != "" {
		if a.potokenURL == "" {
			return sidecarProviders{}, usagef("--player-context-url requires --potoken-url (the WEB stream mints its token there when a context carries none or YouTube rejects it)")
		}
		p, err := waxtap.NewSidecarPlayerContextProvider(a.playerContextURL, waxtap.WithSidecarAPIKey(a.apiKey), waxtap.WithSidecarTimeout(a.sidecarTimeout))
		if err != nil {
			return sidecarProviders{}, usagef("invalid --player-context-url %q: %v", a.playerContextURL, err)
		}
		sc.context = p
	}

	if a.sessionURL != "" {
		if a.visitorData != "" || a.cookiesPath != "" {
			return sidecarProviders{}, usagef("--session-url cannot be combined with --visitor-data/--cookies")
		}
		p, err := waxtap.NewSidecarSessionProvider(a.sessionURL, waxtap.WithSidecarAPIKey(a.apiKey), waxtap.WithSidecarTimeout(a.sidecarTimeout))
		if err != nil {
			return sidecarProviders{}, usagef("invalid --session-url %q: %v", a.sessionURL, err)
		}
		sc.session = p
	}
	// The chosen URL passed its constructor above, so the ping's own derivation
	// cannot fail on it; what the call returns is the daemon's answer. The
	// run's sidecar timeout bounds the ping only when it was set: left alone,
	// the ping keeps the library's allowance for a daemon that is tearing down
	// and relaunching its browser, which the 60 s default would cut short.
	via, pingURL := "", ""
	switch {
	case a.sessionURL != "":
		via, pingURL = "session", a.sessionURL
	case a.playerContextURL != "":
		via, pingURL = "player-context", a.playerContextURL
	case a.potokenURL != "":
		via, pingURL = "po-token", a.potokenURL
	}
	if pingURL != "" {
		opts := []waxtap.SidecarOption{waxtap.WithSidecarAPIKey(a.apiKey)}
		if a.sidecarTimeoutSet {
			opts = append(opts, waxtap.WithSidecarTimeout(a.sidecarTimeout))
		}
		sc.pingVia = via
		sc.ping = func(ctx context.Context) (waxtap.SidecarHealth, error) {
			return waxtap.PingSidecar(ctx, pingURL, opts...)
		}
	}
	sc.webStream = strings.EqualFold(a.client, "web") || strings.EqualFold(a.client, "web_embedded")
	a.sidecars, a.sidecarsBuilt = sc, true
	return sc, nil
}

// externalSession builds the adopted-session inputs: the pull-based --session-url
// provider sc already holds, or a static --visitor-data (+ optional --cookies)
// session. The two sources are mutually exclusive, and --cookies requires
// --visitor-data because adoption skips the bootstrap that would otherwise
// supply visitorData.
func (a *appConfig) externalSession(sc sidecarProviders) (*waxtap.POTokenSession, waxtap.POTokenSessionProvider, error) {
	switch {
	case a.sessionURL != "":
		return nil, sc.session, nil
	case a.visitorData != "" || a.cookiesPath != "":
		if a.visitorData == "" {
			return nil, nil, usagef("--cookies requires --visitor-data: adoption needs the browser's exact visitorData")
		}
		var cookies []*http.Cookie
		if a.cookiesPath != "" {
			parsed, err := waxtap.ParseNetscapeCookies(a.cookiesPath)
			if err != nil {
				// An unreadable --cookies file is invalid CLI input. The underlying
				// error already identifies the file.
				return nil, nil, usagef("%s", err)
			}
			cookies = parsed
		}
		return &waxtap.POTokenSession{VisitorData: a.visitorData, Cookies: cookies}, nil, nil
	default:
		return nil, nil, nil
	}
}

// proxyEnvVars are the variables net/http's ProxyFromEnvironment consults for a
// proxy URL. NO_PROXY is absent on purpose: it only removes hosts, and a
// CONNECT-response hook that never fires costs nothing. ALL_PROXY is absent
// because Go does not read it at all (golang.org/x/net/http/httpproxy takes only
// the four below), so listing it would build a custom transport for traffic that
// then goes direct.
var proxyEnvVars = []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"}

// envProxySet reports whether the environment names a proxy, so the CLI builds its
// own transport (and installs the CONNECT hook) even without --proxy.
func envProxySet() bool {
	for _, k := range proxyEnvVars {
		if strings.TrimSpace(os.Getenv(k)) != "" {
			return true
		}
	}
	return false
}

// proxySchemes are the proxy schemes net/http's transport can use. It is wider
// than the sidecar's http/https rule on purpose: a proxy is a transport, and
// SOCKS is an ordinary way to run one.
var proxySchemes = []string{"http", "https", "socks5", "socks5h"}

// proxyPassword matches the password half of a URL's userinfo, so a rejected
// proxy value can be echoed without echoing a credential.
var proxyPassword = regexp.MustCompile(`(://[^/@:]*):[^@/]*@`)

// redactProxyValue masks the password in a proxy setting. The username stays,
// so the echoed value remains recognizable to whoever configured it.
func redactProxyValue(raw string) string {
	return proxyPassword.ReplaceAllString(raw, "${1}:xxxxx@")
}

// validateProxyURL parses a proxy setting and rejects what the transport could
// not use, so a typo fails at startup with the setting named rather than as an
// opaque per-request failure. An empty value means no proxy and is not an error.
// Every message echoes the value through redactProxyValue: a rejected proxy can
// still carry credentials, and the rejection lands on stderr and in --json.
func validateProxyURL(raw string) (*url.URL, error) {
	if raw == "" {
		return nil, nil
	}
	shown := redactProxyValue(raw)
	u, err := url.Parse(raw)
	if err != nil {
		// A bare "host:port" lands here when the host starts with a digit and in
		// the scheme check below when it starts with a letter, so both messages
		// carry the form. The parse error's own text embeds the raw value, so it
		// is redacted the same way.
		msg := strings.ReplaceAll(err.Error(), raw, shown)
		return nil, usagef("invalid --proxy %q: %s (e.g. http://host:port)", shown, msg)
	}
	if !slices.Contains(proxySchemes, u.Scheme) {
		return nil, usagef("invalid --proxy %q: scheme %q is not supported (use %s, or %s, e.g. http://host:port)",
			shown, u.Scheme, strings.Join(proxySchemes[:len(proxySchemes)-1], ", "), proxySchemes[len(proxySchemes)-1])
	}
	if u.Host == "" {
		return nil, usagef("invalid --proxy %q: missing host (e.g. http://host:port)", shown)
	}
	// url.Parse rejects a port that is not a plain number, so what reaches here is
	// digits and the only mistake left is a number no TCP port can hold. Left
	// unchecked, the transport accepts the setting and every request fails as a
	// proxyconnect error, which classifies as a network failure (exit 9) and buries
	// a typo in a report about the network. Atoi's only possible error on a digit
	// string is an overflow, which is out of range too, so it joins the same branch.
	if port := u.Port(); port != "" {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return nil, usagef("invalid --proxy %q: port %q is out of range (want 1-65535)", shown, port)
		}
	}
	return u, nil
}

// httpClient builds a custom base client only when transport settings require
// one. Returning nil lets the facade install its default jar-backed client.
//
// An environment proxy counts as requiring one: the facade's default client uses
// http.DefaultTransport, which honors ProxyFromEnvironment but carries no
// OnProxyConnectResponse hook, so an HTTPS_PROXY answering 407 would land in the
// unclassified exit-1 bucket. tr.Proxy already defaults to ProxyFromEnvironment,
// so nothing else about that path changes.
func (a *appConfig) httpClient() (*http.Client, error) {
	if a.proxy == "" && !a.insecure && !envProxySet() {
		return nil, nil
	}
	// Whether a proxy is really in play. tr.Proxy is never nil below (it
	// defaults to ProxyFromEnvironment, which simply answers nil per request),
	// so it cannot be the test: --insecure alone would otherwise take the
	// proxy dial bound and the naming wrapper it has no use for.
	proxied := a.proxy != "" || envProxySet()
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	if a.proxy != "" {
		u, err := validateProxyURL(a.proxy)
		if err != nil {
			return nil, err
		}
		tr.Proxy = http.ProxyURL(u)
	}
	// Go turns a non-200 CONNECT response into a bare errors.New(reasonPhrase),
	// which classification cannot read. The hook runs before that, so a typed error
	// carrying the status reaches the exit-code table (9/network) instead of the
	// unclassified default. Only https targets use CONNECT; a plain-http target
	// through an http proxy gets an ordinary response and bypasses this.
	tr.OnProxyConnectResponse = func(_ context.Context, _ *url.URL, _ *http.Request, resp *http.Response) error {
		if resp.StatusCode != http.StatusOK {
			return &proxyStatusError{status: resp.StatusCode}
		}
		return nil
	}
	if a.insecure {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // explicit, diagnostics-only opt-in
	}
	if proxied {
		// A dial through a proxy is a dial to one host on the local network
		// or nearby, so 10 s is already a failure. It matters because the
		// extraction budget is 45 s: a 30 s dial that hangs consumes it
		// before anything can name the proxy. Only with a proxy: --insecure
		// alone dials googlevideo directly, where 30 s is the right bound.
		tr.DialContext = (&net.Dialer{Timeout: proxyDialTimeout, KeepAlive: 30 * time.Second}).DialContext
	}
	// The jar keeps the guest-session bootstrap cookies available behind a proxy.
	jar, _ := cookiejar.New(nil)
	var rt http.RoundTripper = tr
	if proxied {
		rt = &proxyTransport{RoundTripper: tr, proxyFor: tr.Proxy}
	}
	return &http.Client{Transport: rt, Jar: jar}, nil
}

// proxyDialTimeout bounds every dial made while a proxy is configured. A dial
// through a proxy goes to one nearby host, so anything past this is a failure,
// and the bound is what keeps a proxy that never accepts from eating a whole
// extraction budget before it can be named.
const proxyDialTimeout = 10 * time.Second

// proxyTransport names the proxy in a failure the transport left bare. Go's
// getConn returns the context error when the deadline wins the race against a
// proxy dial or CONNECT, so a proxy that never answers under a short budget
// surfaced as "context deadline exceeded" with nothing to act on.
//
// Whether the proxy ever answered is read off httptrace rather than off
// responses: a slow first upstream request through a working proxy must not be
// blamed on the proxy.
//
// Two hooks say it did. GotConn fires once a usable connection is in hand, but
// for an HTTPS target that is after the origin's TLS handshake inside the
// tunnel, so a handshake that hangs would never reach it. TLSHandshakeStart
// fires as that handshake begins, which can only happen through a tunnel the
// proxy opened. A deadline past either is the origin's, not the proxy's.
// The flag is per request, not per transport: one RoundTripper serves the
// whole run, so a sticky one would be set by the first connection any request
// obtained and would silence every later proxy hang.
//
// A 407 needs no flag of its own. It comes back as proxyStatusError, which is
// not a deadline, so the guard below returns it untouched.
type proxyTransport struct {
	http.RoundTripper
	proxyFor func(*http.Request) (*url.URL, error) // tr.Proxy, for the name
}

func (p *proxyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	var answered atomic.Bool
	trace := &httptrace.ClientTrace{
		GotConn:           func(httptrace.GotConnInfo) { answered.Store(true) },
		TLSHandshakeStart: func() { answered.Store(true) },
	}
	r = r.WithContext(httptrace.WithClientTrace(r.Context(), trace))
	resp, err := p.RoundTripper.RoundTrip(r)
	if err == nil || answered.Load() || !errors.Is(err, context.DeadlineExceeded) || httpx.NamesTransportCause(err) {
		return resp, err
	}
	u, perr := p.proxyFor(r)
	if perr != nil || u == nil {
		return resp, err // this request did not go through a proxy
	}
	return nil, &proxyDeadlineError{host: redactProxyValue(u.String()), err: err}
}

// proxyDeadlineError is a budget that expired before the proxy answered
// anything: no connection was obtained, so the deadline is the proxy's to
// explain rather than the upstream host's.
type proxyDeadlineError struct {
	host string
	err  error
}

func (e *proxyDeadlineError) Error() string {
	return fmt.Sprintf("no response from the proxy at %s before the deadline", e.host)
}

func (e *proxyDeadlineError) Unwrap() error { return e.err }

func coalesceString(def string, layers ...*string) string {
	v := def
	for _, l := range layers {
		if l != nil {
			v = *l
		}
	}
	return v
}

func coalesceBool(def bool, layers ...*bool) bool {
	v := def
	for _, l := range layers {
		if l != nil {
			v = *l
		}
	}
	return v
}

func coalesceFloat(def float64, layers ...*float64) float64 {
	v := def
	for _, l := range layers {
		if l != nil {
			v = *l
		}
	}
	return v
}

func coalesceInt(def int, layers ...*int) int {
	v := def
	for _, l := range layers {
		if l != nil {
			v = *l
		}
	}
	return v
}

// coalesceDuration treats the layered values as seconds.
func coalesceDuration(def time.Duration, layers ...*float64) time.Duration {
	v := def
	for _, l := range layers {
		if l != nil {
			v = clampedSeconds(*l)
		}
	}
	return v
}

// clampedSeconds converts a config seconds value to a Duration without the
// overflow the naive multiply hides: past ~292 years of seconds the product
// exceeds int64 and the conversion wraps NEGATIVE, so an absurdly large timeout
// silently became a sub-zero one. Config has no per-key error path here
// (validation runs elsewhere and these are float layers), so the value
// saturates at the type's bounds instead: a 10^15-second timeout behaves as
// "practically none", which is what it meant. Flag-side timestamps reject
// instead (secondsToDuration); a config file is not an interactive surface.
func clampedSeconds(sec float64) time.Duration {
	const maxSec = float64(math.MaxInt64) / float64(time.Second)
	if sec >= maxSec {
		return math.MaxInt64
	}
	if sec <= -maxSec {
		return math.MinInt64
	}
	return time.Duration(sec * float64(time.Second))
}

// flagPtr returns the current flag value only when the user set the flag.
// Reading from the FlagSet lets each command own its flag storage. A flag that
// is absent from the set is treated as unset.
func flagPtr(flags *pflag.FlagSet, name string) *string {
	if !flags.Changed(name) {
		return nil
	}
	v, _ := flags.GetString(name)
	return &v
}

func flagBoolPtr(flags *pflag.FlagSet, name string) *bool {
	if !flags.Changed(name) {
		return nil
	}
	v, _ := flags.GetBool(name)
	return &v
}

func flagFloatPtr(flags *pflag.FlagSet, name string) *float64 {
	if !flags.Changed(name) {
		return nil
	}
	v, _ := flags.GetFloat64(name)
	return &v
}

func flagIntPtr(flags *pflag.FlagSet, name string) *int {
	if !flags.Changed(name) {
		return nil
	}
	v, _ := flags.GetInt(name)
	return &v
}

// flagDurationPtr returns an explicitly set duration in seconds, as expected by
// coalesceDuration.
func flagDurationPtr(flags *pflag.FlagSet, name string) *float64 {
	if !flags.Changed(name) {
		return nil
	}
	d, _ := flags.GetDuration(name)
	s := d.Seconds()
	return &s
}
