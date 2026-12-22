package main

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Netflix/go-env"
	pebbledb "github.com/cockroachdb/pebble"
	"github.com/go-faster/errors"
	boltstor "github.com/gotd/contrib/bbolt"
	"github.com/gotd/contrib/middleware/floodwait"
	"github.com/gotd/contrib/middleware/ratelimit"
	"github.com/gotd/contrib/pebble"
	"github.com/gotd/contrib/storage"
	"github.com/gotd/log/logzap"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/telegram/auth/qrlogin"
	"github.com/gotd/td/telegram/updates"
	"github.com/gotd/td/tg"
	_ "github.com/mattn/go-sqlite3"
	"github.com/sleroq/reactor/src/bot"
	"github.com/sleroq/reactor/src/classifier"
	"github.com/sleroq/reactor/src/db"
	"github.com/sleroq/reactor/src/monitor"
	"go.etcd.io/bbolt"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"golang.org/x/sync/errgroup"
	"golang.org/x/time/rate"
	lj "gopkg.in/natefinch/lumberjack.v2"
)

func sessionFolder(phone string) string {
	var out []rune
	for _, r := range phone {
		if r >= '0' && r <= '9' {
			out = append(out, r)
		}
	}
	if len(out) == 0 {
		return "qr"
	}
	return "phone-" + string(out)
}

type Int64Slice []int64

func (i *Int64Slice) UnmarshalEnvironmentValue(value string) error {
	for part := range strings.SplitSeq(value, ",") {
		number, err := strconv.ParseInt(strings.TrimSpace(part), 10, 64)
		if err != nil {
			return err
		}
		*i = append(*i, number)
	}

	return nil
}

type Environment struct {
	Phone             string `env:"REACTOR_PHONE"`
	TwoFactorPassword string `env:"REACTOR_2FA_PASSWORD"`
	AppID             int    `env:"REACTOR_APP_ID,required=true"`
	AppHash           string `env:"REACTOR_APP_HASH,required=true"`
	CommandBotToken   string `env:"REACTOR_COMMAND_BOT_TOKEN,required=true"`
	SessionDir        string `env:"REACTOR_SESSION_DIR,required=true"`

	WatchedChatIDs          Int64Slice `env:"REACTOR_CHAT_IDS,required=true"`
	DestChannelIDs          Int64Slice `env:"REACTOR_CHANNEL_ID,required=true"`
	DestChannelAccessHashes Int64Slice `env:"REACTOR_CHANNEL_ACCESS_HASH,required=true"`

	NoQuoteWhitelistIDs Int64Slice `env:"REACTOR_NOQUOTE_WHITELIST"`

	Thresholds struct {
		Text                int `env:"REACTOR_TEXT_THRESHOLD,default=31"`
		Photo               int `env:"REACTOR_PHOTO_THRESHOLD,default=23"`
		Forward             int `env:"REACTOR_FORWARD_THRESHOLD,default=23"`
		TextMax             int `env:"REACTOR_TEXT_MAX_THRESHOLD,default=62"`
		PhotoMax            int `env:"REACTOR_PHOTO_MAX_THRESHOLD,default=46"`
		ForwardMax          int `env:"REACTOR_FORWARD_MAX_THRESHOLD,default=46"`
		TextIncreasePercent int `env:"REACTOR_TEXT_THRESHOLD_INCREASE_PERCENT,default=15"`
	}
	ThresholdHistoryDays   int `env:"REACTOR_THRESHOLD_HISTORY_DAYS,default=7"`
	ThresholdMaturityHours int `env:"REACTOR_THRESHOLD_MATURITY_HOURS,default=6"`
	TargetForwardsPerDay   int `env:"REACTOR_TARGET_FORWARDS_PER_DAY,default=3"`

	CheckFrequency struct {
		Wide   int `env:"REACTOR_WIDE_FREQUENCY,default=180"`
		Narrow int `env:"REACTOR_NARROW_FREQUENCY,default=10"`
	}
	CheckRange struct {
		Wide   int `env:"REACTOR_WIDE_RANGE,default=72"`
		Narrow int `env:"REACTOR_NARROW_RANGE,default=1"`
	}

	HealthAddr string `env:"REACTOR_HEALTH_ADDR"`
	StatsAddr  string `env:"REACTOR_STATS_ADDR"`
	StatsKey   string `env:"REACTOR_STATS_KEY"`
	Recover    bool   `env:"REACTOR_RECOVER,default=true"`

	Classifier struct {
		APIKey          string `env:"REACTOR_OPENCODE_API_KEY"`
		BaseURL         string `env:"REACTOR_CLASSIFIER_BASE_URL"`
		Model           string `env:"REACTOR_CLASSIFIER_MODEL,default=hy4-flash"`
		API             string `env:"REACTOR_CLASSIFIER_API,default=chat"`
		SessionID       string `env:"REACTOR_CLASSIFIER_SESSION_ID,default=ses_reactor"`
		ReasoningEffort string `env:"REACTOR_CLASSIFIER_REASONING_EFFORT"`
		Backfill        bool   `env:"REACTOR_CLASSIFIER_BACKFILL,default=false"`
	}
}

type Options struct {
	Env            Environment
	ChatsToMonitor []tg.InputPeerChannel
	DestChannels   []tg.InputPeerClass
}

func prepareInternalLogger(dir string) *zap.Logger {
	logFilePath := filepath.Join(dir, "log.jsonl")

	// Setting up logging to file with rotation.
	//
	// Log to file, so we don't interfere with prompts and messages to user.
	logWriter := zapcore.AddSync(&lj.Logger{
		Filename:   logFilePath,
		MaxBackups: 3,
		MaxSize:    1, // megabytes
		MaxAge:     7, // days
	})
	logCore := zapcore.NewCore(
		zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()),
		logWriter,
		zap.DebugLevel,
	)
	return zap.New(logCore)
}

type TelegramRuntime struct {
	client          *telegram.Client
	api             *tg.Client
	peerDB          *pebble.PeerStorage
	peersDB         *pebbledb.DB
	updatesDB       *bbolt.DB
	updatesRecovery *updates.Manager
	waiter          *floodwait.Waiter
	dispatcher      tg.UpdateDispatcher
	internalLog     *zap.Logger
}

func (r *TelegramRuntime) Close() error {
	return errors.Join(r.updatesDB.Close(), r.peersDB.Close(), r.internalLog.Sync())
}

func prepareTelegramRuntime(
	appID int,
	appHash string,
	sessionDir string,
	logger *zap.SugaredLogger,
	policy updates.Config,
) (*TelegramRuntime, error) {
	if err := os.MkdirAll(sessionDir, 0o700); err != nil {
		return nil, errors.Errorf("create session directory: %w", err)
	}
	cacheDB, err := pebbledb.Open(filepath.Join(sessionDir, "peers.pebble.db"), &pebbledb.Options{})
	if err != nil {
		return nil, errors.Errorf("create pebble storage: %w", err)
	}
	updatesPath := filepath.Join(sessionDir, "updates.bolt.db")
	boltdb, err := bbolt.Open(updatesPath, 0o600, &bbolt.Options{Timeout: 10 * time.Second})
	if err != nil {
		return nil, errors.Join(
			errors.Errorf("create bolt storage: %w", err),
			cacheDB.Close(),
		)
	}
	lg := prepareInternalLogger(sessionDir)
	lg.Info("Storage", zap.String("path", sessionDir))
	peerDB := pebble.NewPeerStorage(cacheDB)
	dispatcher := tg.NewUpdateDispatcher()
	policy.Handler = storage.UpdateHook(dispatcher, peerDB)
	policy.Logger = logzap.New(lg.Named("updates.recovery"))
	policy.Storage = boltstor.NewStateStorage(boltdb)
	policy.AccessHasher = boltstor.NewAccessHasher(boltdb)
	updatesRecovery := updates.New(policy)

	waiter := newWaiter(lg, logger)

	clientOptions := telegram.Options{
		Logger:         logzap.New(lg),
		SessionStorage: &telegram.FileSessionStorage{Path: filepath.Join(sessionDir, "session.json")},
		UpdateHandler:  updatesRecovery,
		Middlewares: []telegram.Middleware{
			waiter,
			ratelimit.New(rate.Every(time.Millisecond*500), 5),
		},
	}

	client := telegram.NewClient(appID, appHash, clientOptions)

	return &TelegramRuntime{
		client:          client,
		dispatcher:      dispatcher,
		internalLog:     lg,
		api:             client.API(),
		peerDB:          peerDB,
		peersDB:         cacheDB,
		updatesDB:       boltdb,
		updatesRecovery: updatesRecovery,
		waiter:          waiter,
	}, nil
}

func newWaiter(lg *zap.Logger, logger *zap.SugaredLogger) *floodwait.Waiter {
	return floodwait.NewWaiter().
		WithServerErrorRetries(2).
		WithAdaptivePacing(time.Second, 30*time.Second).
		WithCallback(func(ctx context.Context, wait floodwait.FloodWait) {
			lg.Warn("Telegram retry", zap.String("method", wait.Name), zap.Duration("wait", wait.Duration), zap.Error(wait.Err))
			logger.Warnw("Telegram retry", "method", wait.Name, "wait", wait.Duration, "error", wait.Err)
		})
}

func run(ctx context.Context, options Options, logger *zap.SugaredLogger) (err error) {
	botDB, err := db.SetupDB()
	if err != nil {
		return errors.Errorf("setting up the database: %w", err)
	}

	defer func() { err = errors.Join(err, botDB.Close()) }()

	runCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	state := newHealth(options)
	gaps := make(chan struct{}, 1)
	policy := recoveryPolicy(options.ChatsToMonitor, gaps, cancel, logger)
	userSessionDir := filepath.Join(options.Env.SessionDir, sessionFolder(options.Env.Phone))
	userRuntime, err := prepareTelegramRuntime(options.Env.AppID, options.Env.AppHash, userSessionDir, logger, policy)
	if err != nil {
		return errors.Errorf("preparing userbot runtime: %w", err)
	}
	defer func() {
		err = errors.Join(err, userRuntime.Close())
	}()

	watcherOptions, err := options.monitorOptions(logger)
	if err != nil {
		return err
	}
	watcher := monitor.New(watcherOptions, botDB, bot.New(userRuntime.api), logger)

	userRuntime.dispatcher.OnNewChannelMessage(func(_ context.Context, _ tg.Entities, u *tg.UpdateNewChannelMessage) error {
		err := ChannelMessageHandler(u.Message, options.ChatsToMonitor, botDB)
		if err != nil {
			cancel(errors.Errorf("store live message: %w", err))
		}
		return err
	})

	commandSessionDir := filepath.Join(options.Env.SessionDir, "command-bot")
	commandRuntime, err := prepareTelegramRuntime(
		options.Env.AppID, options.Env.AppHash, commandSessionDir, logger, updates.Config{},
	)
	if err != nil {
		return errors.Errorf("preparing command bot runtime: %w", err)
	}
	defer func() {
		err = errors.Join(err, commandRuntime.Close())
	}()

	monitoring := func() error {
		return runMonitoringClient(runCtx, userRuntime, watcher, options, logger, botDB, gaps, state)
	}
	commands := func() error {
		return runCommandClient(runCtx, commandRuntime, watcher, options, logger, state)
	}
	runServices(runCtx, cancel, options, state, logger, monitoring, commands)
	cause := context.Cause(runCtx)
	if errors.Is(cause, context.Canceled) && ctx.Err() != nil {
		return nil
	}
	return cause
}

func runServices(ctx context.Context, cancel context.CancelCauseFunc, options Options, state *health, logger *zap.SugaredLogger, monitoring, commands func() error) {
	var group sync.WaitGroup
	start := func(name string, work func() error) {
		group.Go(func() {
			runErr := work()
			if ctx.Err() == nil {
				if runErr == nil {
					runErr = errors.New("unexpected exit")
				}
				cancel(errors.Errorf("%s: %w", name, runErr))
			}
		})
	}
	start("watchdog", func() error { return state.watch(ctx) })
	if options.Env.HealthAddr != "" {
		start("health listener", func() error { return state.serve(ctx, options.Env.HealthAddr) })
	}
	if options.Env.StatsAddr != "" {
		start("stats listener", func() error { return serveStats(ctx, options, logger) })
	}
	start("monitoring client", monitoring)
	start("command client", commands)
	group.Wait()
}

func recoveryPolicy(sources []tg.InputPeerChannel, gaps chan<- struct{}, cancel context.CancelCauseFunc, logger *zap.SugaredLogger) updates.Config {
	signalGap := func() {
		select {
		case gaps <- struct{}{}:
		default:
		}
	}
	channelGap := func(id int64) {
		if monitorsChannel(sources, id) {
			logger.Warnw("reconciling channel gap", "chat", id)
			signalGap()
		}
	}
	return updates.Config{
		StopOnApplyError:                true,
		MaxChannelDifferenceConcurrency: 2,
		OnChannelGap:                    func(gap updates.ChannelGap) { channelGap(gap.ChannelID) },
		OnTooLong:                       signalGap,
		OnLoadChannelStateFailed:        channelGap,
		OnChannelInaccessible: func(id int64) {
			if monitorsChannel(sources, id) {
				cancel(errors.Errorf("lost access to monitored chat %d", id))
			}
		},
	}
}

func (options Options) monitorOptions(logger *zap.SugaredLogger) (monitor.Options, error) {
	var scorer monitor.Classifier
	if options.Env.Classifier.APIKey != "" {
		c, err := classifier.New(classifier.Config{
			APIKey:          options.Env.Classifier.APIKey,
			BaseURL:         options.Env.Classifier.BaseURL,
			Model:           options.Env.Classifier.Model,
			API:             options.Env.Classifier.API,
			SessionID:       options.Env.Classifier.SessionID,
			ReasoningEffort: options.Env.Classifier.ReasoningEffort,
		})
		if err != nil {
			return monitor.Options{}, errors.Errorf("initializing classifier: %w", err)
		}
		scorer = c
		logger.Infow("Reply/emoji classifier enabled",
			"model", options.Env.Classifier.Model,
			"api", options.Env.Classifier.API,
			"backfill", options.Env.Classifier.Backfill,
		)
	}

	return monitor.Options{
		Thresholds:             monitor.Thresholds(options.Env.Thresholds),
		ThresholdHistoryWindow: time.Duration(options.Env.ThresholdHistoryDays) * 24 * time.Hour,
		ThresholdMaturityAge:   time.Duration(options.Env.ThresholdMaturityHours) * time.Hour,
		TargetForwardsPerDay:   options.Env.TargetForwardsPerDay,
		Chats: monitor.Chats{
			Sources:      options.ChatsToMonitor,
			Destinations: options.DestChannels,
		},
		NoQuoteWhitelist:   options.Env.NoQuoteWhitelistIDs,
		Recover:            options.Env.Recover,
		NarrowFrequency:    time.Duration(options.Env.CheckFrequency.Narrow) * time.Minute,
		WideFrequency:      time.Duration(options.Env.CheckFrequency.Wide) * time.Minute,
		NarrowRange:        time.Duration(options.Env.CheckRange.Narrow) * time.Hour,
		WideRange:          time.Duration(options.Env.CheckRange.Wide) * time.Hour,
		Classifier:         scorer,
		ClassifierBackfill: options.Env.Classifier.Backfill,
	}, nil
}

func runMonitoringClient(ctx context.Context, runtime *TelegramRuntime, watcher *monitor.Monitor, options Options, logger *zap.SugaredLogger, database *sql.DB, gaps <-chan struct{}, state *health) error {
	loggedIn := qrlogin.OnLoginToken(runtime.dispatcher)
	return runtime.waiter.Run(ctx, func(ctx context.Context) error {
		if err := runtime.client.Run(ctx, func(ctx context.Context) error {
			if err := authViaQR(ctx, runtime.client, loggedIn, options.Env.TwoFactorPassword, logger); err != nil {
				return errors.Errorf("auth: %w", err)
			}

			self, err := runtime.client.Self(ctx)
			if err != nil {
				return errors.Errorf("call self: %w", err)
			}

			name := self.FirstName
			if self.Username != "" {
				name = fmt.Sprintf("%s (@%s)", name, self.Username)
			}
			logger.Info("Current user:", name)

			runtime.internalLog.Info("Login",
				zap.String("first_name", self.FirstName),
				zap.String("last_name", self.LastName),
				zap.String("username", self.Username),
				zap.Int64("id", self.ID),
			)

			if err := prepareSources(ctx, runtime, database, options.ChatsToMonitor, self.ID); err != nil {
				return errors.Errorf("resolve watched channels: %w", err)
			}
			runUpdates := func(ctx context.Context, started func(context.Context)) error {
				return runtime.updatesRecovery.Run(ctx, runtime.api, self.ID, updates.AuthOptions{IsBot: self.Bot, OnStart: started})
			}
			return runLiveRecovery(ctx, func(ctx context.Context) error {
				progress := monitor.Progress{Rating: state.progress, History: state.history, Backfill: state.backfill}
				return watcher.Run(ctx, runtime.api, gaps, progress)
			}, runUpdates)
		}); err != nil {
			return errors.Errorf("running monitoring client: %w", err)
		}

		return nil
	})
}

func runLiveRecovery(ctx context.Context, monitor func(context.Context) error, updates func(context.Context, func(context.Context)) error) error {
	group, ctx := errgroup.WithContext(ctx)
	ready := make(chan struct{})
	group.Go(func() error {
		err := updates(ctx, func(context.Context) { close(ready) })
		if err == nil && ctx.Err() == nil {
			return errors.New("update manager stopped")
		}
		return err
	})
	group.Go(func() error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ready:
		}
		err := monitor(ctx)
		if err == nil && ctx.Err() == nil {
			return errors.New("monitor stopped")
		}
		return err
	})
	return group.Wait()
}

func runCommandClient(
	ctx context.Context,
	runtime *TelegramRuntime,
	watcher *monitor.Monitor,
	options Options,
	logger *zap.SugaredLogger,
	state *health,
) error {
	return runtime.waiter.Run(ctx, func(ctx context.Context) error {
		if err := runtime.client.Run(ctx, func(ctx context.Context) error {
			status, err := runtime.client.Auth().Status(ctx)
			if err != nil {
				return errors.Errorf("checking command bot auth status: %w", err)
			}

			if !status.Authorized {
				if _, err := runtime.client.Auth().Bot(ctx, options.Env.CommandBotToken); err != nil {
					return errors.Errorf("authorizing command bot: %w", err)
				}
			}

			self, err := runtime.client.Self(ctx)
			if err != nil {
				return errors.Errorf("getting command bot self: %w", err)
			}
			tokenBotID, err := commandBotID(options.Env.CommandBotToken)
			if err != nil {
				return errors.Errorf("parsing command bot token: %w", err)
			}
			if self.ID != tokenBotID {
				return fmt.Errorf(
					"command bot session belongs to @%s (%d), but configured token belongs to bot %d; remove %s and restart",
					self.Username,
					self.ID,
					tokenBotID,
					filepath.Join(options.Env.SessionDir, "command-bot"),
				)
			}

			runtime.internalLog.Info("Login",
				zap.String("first_name", self.FirstName),
				zap.String("last_name", self.LastName),
				zap.String("username", self.Username),
				zap.Int64("id", self.ID),
			)
			logger.Infow("Command bot connected", "username", self.Username, "id", self.ID)
			runtime.registerCommandHandlers(watcher, self.Username, options, logger)

			auth := updates.AuthOptions{IsBot: true, OnStart: func(context.Context) { state.commandStarted() }}
			return runtime.updatesRecovery.Run(ctx, runtime.api, self.ID, auth)
		}); err != nil {
			return errors.Errorf("running command bot client: %w", err)
		}

		return nil
	})
}

func (r *TelegramRuntime) registerCommandHandlers(watcher *monitor.Monitor, username string, options Options, logger *zap.SugaredLogger) {
	commands := commandHandler{peerDB: r.peerDB, watcher: watcher, bot: bot.New(r.api), username: username}
	log := logger.Named("command_message_handler")
	handler := func(ctx context.Context, msg tg.MessageClass) error {
		err := commands.handle(ctx, msg, options, log)
		if err != nil {
			logger.Errorw("Error in command message handler", "error", err)
		}

		return err
	}

	r.dispatcher.OnNewMessage(func(ctx context.Context, _ tg.Entities, u *tg.UpdateNewMessage) error {
		return handler(ctx, u.Message)
	})

	r.dispatcher.OnNewChannelMessage(func(ctx context.Context, _ tg.Entities, u *tg.UpdateNewChannelMessage) error {
		return handler(ctx, u.Message)
	})
}

func commandBotID(token string) (int64, error) {
	id, _, ok := strings.Cut(token, ":")
	if !ok {
		return 0, errors.New("token has no separator")
	}

	botID, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return 0, errors.Errorf("parsing bot ID: %w", err)
	}
	return botID, nil
}

func prepareOptions() (Options, error) {
	var environment Environment
	if _, err := env.UnmarshalFromEnviron(&environment); err != nil {
		return Options{}, errors.Errorf("unmarshalling environment: %w", err)
	}
	if err := environment.validate(); err != nil {
		return Options{}, err
	}

	options := Options{Env: environment}
	for _, chatID := range environment.WatchedChatIDs {
		chatID = bareChannelID(chatID)
		if chatID <= 0 || monitorsChannel(options.ChatsToMonitor, chatID) {
			return Options{}, errors.Errorf("expected unique positive Telegram channel ID, got %d", chatID)
		}
		options.ChatsToMonitor = append(options.ChatsToMonitor, tg.InputPeerChannel{ChannelID: chatID})
	}

	for i, channelID := range environment.DestChannelIDs {
		options.DestChannels = append(options.DestChannels, &tg.InputPeerChannel{
			ChannelID:  bareChannelID(channelID),
			AccessHash: environment.DestChannelAccessHashes[i],
		})
	}

	return options, nil
}

func (e Environment) validate() error {
	if (e.StatsAddr == "") != (e.StatsKey == "") {
		return errors.New("REACTOR_STATS_ADDR and REACTOR_STATS_KEY must be configured together")
	}
	if err := e.validateThresholds(); err != nil {
		return err
	}
	if len(e.WatchedChatIDs) == 0 || len(e.DestChannelIDs) == 0 {
		return errors.New("source and destination channels required")
	}
	if e.CheckFrequency.Narrow <= 0 || e.CheckFrequency.Wide <= 0 ||
		e.CheckRange.Narrow <= 0 || e.CheckRange.Wide < e.CheckRange.Narrow {
		return errors.New("invalid monitoring frequency or range")
	}
	if len(e.DestChannelIDs) != len(e.DestChannelAccessHashes) {
		return errors.New("dest channel id and access hash should have the same length")
	}
	return nil
}

func (e Environment) validateThresholds() error {
	t := e.Thresholds
	if err := validateThresholds("text", t.Text, t.TextMax); err != nil {
		return err
	}
	if err := validateThresholds("photo", t.Photo, t.PhotoMax); err != nil {
		return err
	}
	if err := validateThresholds("forward", t.Forward, t.ForwardMax); err != nil {
		return err
	}
	if t.TextIncreasePercent < 0 {
		return errors.New("text threshold increase percent must be non-negative")
	}
	maximumMediaThreshold := max(t.PhotoMax, t.ForwardMax)
	if t.TextMax < monitor.TextThresholdMinimum(maximumMediaThreshold, t.TextIncreasePercent) {
		return fmt.Errorf(
			"text maximum threshold must be at least %d%% higher than photo and forward maximum thresholds",
			t.TextIncreasePercent,
		)
	}
	if e.ThresholdHistoryDays <= 0 {
		return errors.New("threshold history days must be positive")
	}
	if e.ThresholdMaturityHours <= 0 {
		return errors.New("threshold maturity hours must be positive")
	}
	if e.TargetForwardsPerDay <= 0 {
		return errors.New("target forwards per day must be positive")
	}
	return nil
}

const channelMark = -1_000_000_000_000

func bareChannelID(id int64) int64 {
	if id < channelMark {
		return channelMark - id
	}
	return id
}

func validateThresholds(name string, minimum, maximum int) error {
	if minimum < 0 || maximum < 0 {
		return fmt.Errorf("%s thresholds must be non-negative", name)
	}
	if minimum > maximum {
		return fmt.Errorf("%s minimum threshold must not exceed maximum threshold", name)
	}

	return nil
}

func main() {
	prodLogger, err := zap.NewDevelopment()
	if err != nil {
		log.Fatal(err)
	}
	logger := prodLogger.Sugar()

	options, err := prepareOptions()
	if err != nil {
		logger.Fatal(err)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	if err := run(ctx, options, logger); err != nil {
		logger.Fatal("Error", zap.Error(err))
	}
	logger.Info("Closed")
}
