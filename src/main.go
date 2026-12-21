package main

import (
	"context"
	"database/sql"
	"fmt"
	"golang.org/x/sync/errgroup"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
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
	botWrapper "github.com/sleroq/reactor/src/bot"
	"github.com/sleroq/reactor/src/db"
	"github.com/sleroq/reactor/src/monitor"
	"go.etcd.io/bbolt"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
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
	Recover    bool   `env:"REACTOR_RECOVER,default=true"`
}

type Options struct {
	Env              Environment
	ChatsToMonitor   []tg.InputPeerChannel
	NoQuoteWhitelist []int64
	DestChannels     []tg.InputPeerClass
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
	loggedIn        qrlogin.LoggedIn
}

func (r *TelegramRuntime) Close() error {
	return errors.Join(r.updatesDB.Close(), r.peersDB.Close())
}

func prepareTelegramRuntime(
	appID int,
	appHash string,
	sessionDir string,
	logger *zap.SugaredLogger,
	lg *zap.Logger,
	dispatcher tg.UpdateDispatcher,
	policy updates.Config,
) (*TelegramRuntime, error) {
	sessionStorage := &telegram.FileSessionStorage{
		Path: filepath.Join(sessionDir, "session.json"),
	}
	cacheDB, err := pebbledb.Open(filepath.Join(sessionDir, "peers.pebble.db"), &pebbledb.Options{})
	if err != nil {
		return nil, errors.Wrap(err, "create pebble storage")
	}
	peerDB := pebble.NewPeerStorage(cacheDB)
	lg.Info("Storage", zap.String("path", sessionDir))

	updateHandler := storage.UpdateHook(dispatcher, peerDB)

	boltdb, err := bbolt.Open(filepath.Join(sessionDir, "updates.bolt.db"), 0600, &bbolt.Options{Timeout: 10 * time.Second})
	if err != nil {
		return nil, errors.Join(
			errors.Wrap(err, "create bolt storage"),
			cacheDB.Close(),
		)
	}
	policy.Handler = updateHandler
	policy.Logger = logzap.New(lg.Named("updates.recovery"))
	policy.Storage = boltstor.NewStateStorage(boltdb)
	policy.AccessHasher = boltstor.NewAccessHasher(boltdb)
	updatesRecovery := updates.New(policy)

	waiter := floodwait.NewWaiter().WithServerErrorRetries(2).WithAdaptivePacing(time.Second, 30*time.Second).WithCallback(func(ctx context.Context, wait floodwait.FloodWait) {
		lg.Warn("Telegram retry", zap.String("method", wait.Name), zap.Duration("wait", wait.Duration), zap.Error(wait.Err))
		logger.Warnw("Telegram retry", "method", wait.Name, "wait", wait.Duration, "error", wait.Err)
	})

	clientOptions := telegram.Options{
		Logger:         logzap.New(lg),
		SessionStorage: sessionStorage,
		UpdateHandler:  updatesRecovery,
		Middlewares: []telegram.Middleware{
			waiter,
			ratelimit.New(rate.Every(time.Millisecond*500), 5),
		},
	}

	client := telegram.NewClient(appID, appHash, clientOptions)
	api := client.API()

	return &TelegramRuntime{
		client:          client,
		api:             api,
		peerDB:          peerDB,
		peersDB:         cacheDB,
		updatesDB:       boltdb,
		updatesRecovery: updatesRecovery,
		waiter:          waiter,
	}, nil
}

func run(ctx context.Context, options Options, logger *zap.SugaredLogger) (err error) {
	userSessionDir := filepath.Join(options.Env.SessionDir, sessionFolder(options.Env.Phone))
	if err := os.MkdirAll(userSessionDir, 0700); err != nil {
		return errors.Wrap(err, "create userbot session dir")
	}

	commandSessionDir := filepath.Join(options.Env.SessionDir, "command-bot")
	if err := os.MkdirAll(commandSessionDir, 0700); err != nil {
		return errors.Wrap(err, "create command bot session dir")
	}

	userInternalLogger := prepareInternalLogger(userSessionDir)
	defer func() { _ = userInternalLogger.Sync() }()

	commandInternalLogger := prepareInternalLogger(commandSessionDir)
	defer func() { _ = commandInternalLogger.Sync() }()

	botDB, err := db.SetupDB()
	if err != nil {
		return errors.Wrap(err, "setting up the database")
	}

	defer func() {
		if closeErr := botDB.Close(); closeErr != nil {
			if err != nil {
				err = errors.Wrap(err, closeErr.Error())
			} else {
				err = closeErr
			}
		}
	}()

	runCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	state := &health{started: time.Now(), chats: make(map[int64]chatProgress), requireHistory: options.Env.Recover}
	for _, source := range options.ChatsToMonitor {
		state.chats[source.ChannelID] = chatProgress{}
	}
	gaps := make(chan struct{}, 1)
	signalGap := func() {
		select {
		case gaps <- struct{}{}:
		default:
		}
	}
	channelGap := func(id int64) {
		if monitorsChannel(options.ChatsToMonitor, id) {
			logger.Warnw("reconciling channel gap", "chat", id)
			signalGap()
		}
	}
	policy := updates.Config{
		StopOnApplyError:                true,
		MaxChannelDifferenceConcurrency: 2,
		OnChannelGap:                    func(gap updates.ChannelGap) { channelGap(gap.ChannelID) },
		OnTooLong:                       signalGap,
		OnLoadChannelStateFailed:        channelGap,
		OnChannelInaccessible: func(id int64) {
			if monitorsChannel(options.ChatsToMonitor, id) {
				cancel(errors.Errorf("lost access to monitored chat %d", id))
			}
		},
	}
	userDispatcher := tg.NewUpdateDispatcher()
	userRuntime, err := prepareTelegramRuntime(options.Env.AppID, options.Env.AppHash, userSessionDir,
		logger, userInternalLogger, userDispatcher, policy)
	if err != nil {
		return errors.Wrap(err, "preparing userbot runtime")
	}
	defer func() {
		err = errors.Join(err, userRuntime.Close())
	}()
	userRuntime.loggedIn = qrlogin.OnLoginToken(userDispatcher)

	userBot := botWrapper.New(runCtx, userRuntime.api)
	watcherOptions := monitor.Options{
		Thresholds:             monitor.Thresholds(options.Env.Thresholds),
		ThresholdHistoryWindow: time.Duration(options.Env.ThresholdHistoryDays) * 24 * time.Hour,
		ThresholdMaturityAge:   time.Duration(options.Env.ThresholdMaturityHours) * time.Hour,
		TargetForwardsPerDay:   options.Env.TargetForwardsPerDay,
		Chats: monitor.Chats{
			Sources:      options.ChatsToMonitor,
			Destinations: options.DestChannels,
		},
		NoQuoteWhitelist: options.NoQuoteWhitelist,
		Recover:          options.Env.Recover,
		NarrowFrequency:  time.Duration(options.Env.CheckFrequency.Narrow) * time.Minute,
		WideFrequency:    time.Duration(options.Env.CheckFrequency.Wide) * time.Minute,
		NarrowRange:      time.Duration(options.Env.CheckRange.Narrow) * time.Hour,
		WideRange:        time.Duration(options.Env.CheckRange.Wide) * time.Hour,
	}
	watcher := monitor.New(watcherOptions, botDB, userBot, logger)

	userDispatcher.OnNewChannelMessage(func(_ context.Context, _ tg.Entities, u *tg.UpdateNewChannelMessage) error {
		err := ChannelMessageHandler(u.Message, options.ChatsToMonitor, botDB)
		if err != nil {
			cancel(errors.Wrap(err, "store live message"))
		}
		return err
	})

	commandDispatcher := tg.NewUpdateDispatcher()
	commandRuntime, err := prepareTelegramRuntime(
		options.Env.AppID,
		options.Env.AppHash,
		commandSessionDir,
		logger,
		commandInternalLogger,
		commandDispatcher,
		updates.Config{},
	)
	if err != nil {
		return errors.Wrap(err, "preparing command bot runtime")
	}
	defer func() {
		err = errors.Join(err, commandRuntime.Close())
	}()

	commandBot := botWrapper.New(runCtx, commandRuntime.api)

	var group errgroup.Group
	start := func(name string, work func() error) {
		group.Go(func() error {
			runErr := work()
			if runCtx.Err() == nil {
				if runErr == nil {
					runErr = errors.New("unexpected exit")
				}
				cancel(errors.Wrap(runErr, name))
			}
			return runErr
		})
	}
	start("watchdog", func() error { return state.watch(runCtx) })
	if options.Env.HealthAddr != "" {
		start("health listener", func() error { return state.serve(runCtx, options.Env.HealthAddr) })
	}
	start("monitoring client", func() error {
		return runMonitoringClient(runCtx, userRuntime, watcher, options, userInternalLogger, logger, botDB, gaps, state)
	})
	start("command client", func() error {
		return runCommandClient(runCtx, commandRuntime, commandDispatcher, watcher, commandBot,
			options, commandInternalLogger, logger, state)
	})
	_ = group.Wait()
	cause := context.Cause(runCtx)
	if errors.Is(cause, context.Canceled) && ctx.Err() != nil {
		return nil
	}
	return cause
}

func runMonitoringClient(ctx context.Context, runtime *TelegramRuntime, watcher *monitor.Monitor, options Options, lg *zap.Logger, logger *zap.SugaredLogger, database *sql.DB, gaps <-chan struct{}, state *health) error {
	return runtime.waiter.Run(ctx, func(ctx context.Context) error {
		if err := runtime.client.Run(ctx, func(ctx context.Context) error {
			if err := authViaQR(ctx, runtime.client, runtime.loggedIn, options.Env.TwoFactorPassword, logger); err != nil {
				return errors.Wrap(err, "auth")
			}

			self, err := runtime.client.Self(ctx)
			if err != nil {
				return errors.Wrap(err, "call self")
			}

			name := self.FirstName
			if self.Username != "" {
				name = fmt.Sprintf("%s (@%s)", name, self.Username)
			}
			logger.Info("Current user:", name)

			lg.Info("Login",
				zap.String("first_name", self.FirstName),
				zap.String("last_name", self.LastName),
				zap.String("username", self.Username),
				zap.Int64("id", self.ID),
			)

			if err := prepareSources(ctx, runtime, database, options.ChatsToMonitor, self.ID); err != nil {
				return errors.Wrap(err, "resolve watched channels")
			}
			runUpdates := func(ctx context.Context, started func(context.Context)) error {
				return runtime.updatesRecovery.Run(ctx, runtime.api, self.ID, updates.AuthOptions{IsBot: self.Bot, OnStart: started})
			}
			return runLiveRecovery(ctx, func(ctx context.Context) error {
				progress := monitor.Progress{Rating: state.progress, History: state.history}
				return watcher.Run(ctx, runtime.api, gaps, progress)
			}, runUpdates)
		}); err != nil {
			return errors.Wrap(err, "running monitoring client")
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
	dispatcher tg.UpdateDispatcher,
	watcher *monitor.Monitor,
	commandBot *botWrapper.Bot,
	options Options,
	lg *zap.Logger,
	logger *zap.SugaredLogger,
	state *health,
) error {
	return runtime.waiter.Run(ctx, func(ctx context.Context) error {
		if err := runtime.client.Run(ctx, func(ctx context.Context) error {
			status, err := runtime.client.Auth().Status(ctx)
			if err != nil {
				return errors.Wrap(err, "checking command bot auth status")
			}

			if !status.Authorized {
				if _, err := runtime.client.Auth().Bot(ctx, options.Env.CommandBotToken); err != nil {
					return errors.Wrap(err, "authorizing command bot")
				}
			}

			self, err := runtime.client.Self(ctx)
			if err != nil {
				return errors.Wrap(err, "getting command bot self")
			}
			tokenBotID, err := commandBotID(options.Env.CommandBotToken)
			if err != nil {
				return errors.Wrap(err, "parsing command bot token")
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

			lg.Info("Login",
				zap.String("first_name", self.FirstName),
				zap.String("last_name", self.LastName),
				zap.String("username", self.Username),
				zap.Int64("id", self.ID),
			)
			logger.Infow("Command bot connected", "username", self.Username, "id", self.ID)
			registerCommandHandlers(dispatcher, runtime.peerDB, watcher, commandBot, self.Username, options, logger)

			auth := updates.AuthOptions{IsBot: true, OnStart: func(context.Context) { state.commandStarted() }}
			return runtime.updatesRecovery.Run(ctx, runtime.api, self.ID, auth)
		}); err != nil {
			return errors.Wrap(err, "running command bot client")
		}

		return nil
	})
}

func registerCommandHandlers(
	dispatcher tg.UpdateDispatcher,
	peerDB *pebble.PeerStorage,
	watcher *monitor.Monitor,
	commandBot *botWrapper.Bot,
	username string,
	options Options,
	logger *zap.SugaredLogger,
) {
	handler := func(ctx context.Context, msg tg.MessageClass) error {
		handlerCtx := CommandHandlerContext{
			ctx:      ctx,
			u:        msg,
			peerDB:   peerDB,
			watcher:  watcher,
			bot:      commandBot,
			username: username,
		}

		err := CommandMessageHandler(handlerCtx, options, logger.Named("command_message_handler"))
		if err != nil {
			logger.Errorw("Error in command message handler", "error", err)
		}

		return err
	}

	dispatcher.OnNewMessage(func(ctx context.Context, _ tg.Entities, u *tg.UpdateNewMessage) error {
		return handler(ctx, u.Message)
	})

	dispatcher.OnNewChannelMessage(func(ctx context.Context, _ tg.Entities, u *tg.UpdateNewChannelMessage) error {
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
		return 0, errors.Wrap(err, "parsing bot ID")
	}
	return botID, nil
}

func prepareOptions() (options Options, err error) {
	var environment Environment
	_, err = env.UnmarshalFromEnviron(&environment)
	if err != nil {
		return options, errors.Wrap(err, "unmarshalling environment")
	}
	options.Env = environment
	if err := validateThresholds("text", environment.Thresholds.Text, environment.Thresholds.TextMax); err != nil {
		return options, err
	}
	if err := validateThresholds("photo", environment.Thresholds.Photo, environment.Thresholds.PhotoMax); err != nil {
		return options, err
	}
	if err := validateThresholds("forward", environment.Thresholds.Forward, environment.Thresholds.ForwardMax); err != nil {
		return options, err
	}
	if environment.Thresholds.TextIncreasePercent < 0 {
		return options, errors.New("text threshold increase percent must be non-negative")
	}
	maximumMediaThreshold := max(environment.Thresholds.PhotoMax, environment.Thresholds.ForwardMax)
	if environment.Thresholds.TextMax < thresholdWithIncrease(maximumMediaThreshold, environment.Thresholds.TextIncreasePercent) {
		return options, fmt.Errorf("text maximum threshold must be at least %d%% higher than photo and forward maximum thresholds", environment.Thresholds.TextIncreasePercent)
	}
	if environment.ThresholdHistoryDays <= 0 {
		return options, errors.New("threshold history days must be positive")
	}
	if environment.ThresholdMaturityHours <= 0 {
		return options, errors.New("threshold maturity hours must be positive")
	}
	if environment.TargetForwardsPerDay <= 0 {
		return options, errors.New("target forwards per day must be positive")
	}

	if len(environment.WatchedChatIDs) == 0 || len(environment.DestChannelIDs) == 0 {
		return options, errors.New("source and destination channels required")
	}
	if environment.CheckFrequency.Narrow <= 0 || environment.CheckFrequency.Wide <= 0 || environment.CheckRange.Narrow <= 0 || environment.CheckRange.Wide < environment.CheckRange.Narrow {
		return options, errors.New("invalid monitoring frequency or range")
	}
	for _, chatID := range environment.WatchedChatIDs {
		if chatID < -1000000000000 {
			chatID = -1000000000000 - chatID
		}
		if chatID <= 0 || monitorsChannel(options.ChatsToMonitor, chatID) {
			return options, errors.Errorf("expected unique positive Telegram channel ID, got %d", chatID)
		}
		channel := tg.InputPeerChannel{
			ChannelID: chatID,
		}
		options.ChatsToMonitor = append(options.ChatsToMonitor, channel)
	}

	for _, chatID := range environment.NoQuoteWhitelistIDs {
		options.NoQuoteWhitelist = append(options.NoQuoteWhitelist, chatID)
	}

	if len(environment.DestChannelIDs) != len(environment.DestChannelAccessHashes) {
		return options, errors.New("dest channel id and access hash should have the same length")
	}
	for i, channelID := range environment.DestChannelIDs {
		channel := tg.InputPeerChannel{
			ChannelID:  channelID,
			AccessHash: environment.DestChannelAccessHashes[i],
		}
		options.DestChannels = append(options.DestChannels, &channel)
	}

	return options, nil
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

func thresholdWithIncrease(threshold, increasePercent int) int {
	return (threshold*(100+increasePercent) + 99) / 100
}

func main() {
	prodLogger, err := zap.NewDevelopment()
	logger := prodLogger.Sugar()
	if err != nil {
		log.Fatal(err)
	}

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
