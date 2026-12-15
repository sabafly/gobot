/*
 * gobot -- a useful discord bot
 *
 * Copyright (C) 2024 Sabafly Developers
 *
 * This program is free software: you can redistribute it and/or modify
 * it under the terms of the GNU Affero General Public License as published by
 * the Free Software Foundation, either version 3 of the License, or
 * (at your option) any later version.
 *
 * This program is distributed in the hope that it will be useful,
 * but WITHOUT ANY WARRANTY; without even the implied warranty of
 * MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
 * GNU Affero General Public License for more details.
 *
 * You should have received a copy of the GNU Affero General Public License
 * along with this program.  If not, see <https://www.gnu.org/licenses/>.
 *
 */

package bot

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/pprof"
	"net/url"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/events"

	"github.com/sabafly/gobot/database"

	"github.com/disgoorg/disgo"
	"github.com/disgoorg/disgo/bot"
	"github.com/disgoorg/disgo/cache"
	"github.com/disgoorg/disgo/gateway"
	"github.com/disgoorg/disgo/rest"
	"github.com/disgoorg/disgo/sharding"
	"github.com/disgoorg/snowflake/v2"
	_ "github.com/go-sql-driver/mysql"
	"github.com/joho/godotenv"
	"github.com/spf13/cobra"

	"github.com/sabafly/gobot/bot/commands"
	bbsCmd "github.com/sabafly/gobot/bot/commands/bbs"
	"github.com/sabafly/gobot/bot/components"
	"github.com/sabafly/gobot/bot/components/generic"
	"github.com/sabafly/gobot/internal/admin"
	"github.com/sabafly/gobot/internal/bbs"
	"github.com/sabafly/gobot/internal/bbs/discordsync"
	"github.com/sabafly/gobot/internal/bbs/federation"
	"github.com/sabafly/gobot/internal/bbs/gormstore"
	"github.com/sabafly/gobot/internal/discordutil"
	"github.com/sabafly/gobot/internal/emoji"
	"github.com/sabafly/gobot/internal/i18n"
)

var cmd = &cobra.Command{
	Use:   "bot",
	Short: "botを起動する",
	RunE: func(cmd *cobra.Command, args []string) error {
		return run()
	},
}

const (
	defaultPprofAddr    = "127.0.0.1:6060"
	discordCloseTimeout = 5 * time.Second
)

type readyWaiter struct {
	once sync.Once
	ch   chan struct{}
}

func newReadyWaiter() *readyWaiter {
	return &readyWaiter{
		ch: make(chan struct{}),
	}
}

func (w *readyWaiter) Signal() {
	w.once.Do(func() {
		close(w.ch)
	})
}

func (w *readyWaiter) Wait(ctx context.Context) error {
	select {
	case <-w.ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func closeDiscordClient(client interface{ Close(context.Context) }) {
	if client == nil {
		return
	}
	closeCtx, cancel := context.WithTimeout(context.Background(), discordCloseTimeout)
	defer cancel()
	client.Close(closeCtx)
}

func closeGormDB(gormDB *database.DB) error {
	if gormDB == nil || gormDB.DB == nil {
		return nil
	}
	sqlDB, err := gormDB.DB.DB()
	if err != nil {
		slog.Error("データベース接続の取得に失敗しました", slog.Any("error", err))
		return err
	}
	if err := sqlDB.Close(); err != nil {
		slog.Error("データベース接続のクローズに失敗しました", slog.Any("error", err))
		return err
	}
	return nil
}

func init() {
	cmd.Flags().BoolVarP(&usePprof, "pprof", "p", false, "pprofを有効にする")
	cmd.Flags().StringVar(&pprofAddr, "pprof-addr", defaultPprofAddr, "pprofのリッスンアドレス")
	cmd.Flags().BoolVarP(&isDebug, "debug", "d", false, "デバッグモードを有効にする")
}

var (
	usePprof  bool
	pprofAddr string
	isDebug   bool
)

func Command() *cobra.Command {
	return cmd
}

var (
	version string
)

func init() {
	buildInfo, ok := debug.ReadBuildInfo()
	if ok {
		version = buildInfo.Main.Version
	}
}

type LogLevel struct{}

func (l LogLevel) Level() slog.Level {
	if isDebug {
		return slog.LevelDebug
	}
	return slog.LevelInfo
}

func newPprofServer(addr string) *http.Server {
	if strings.TrimSpace(addr) == "" {
		addr = defaultPprofAddr
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	return &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
}

func servePprof(ctx context.Context, srv *http.Server) error {
	errCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return srv.Shutdown(shutCtx)
	}
}

func run() error {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM, syscall.SIGQUIT)

	var pprofDone chan struct{}
	defer func() {
		cancel()
		if pprofDone != nil {
			<-pprofDone
		}
	}()

	if usePprof {
		pprofSrv := newPprofServer(pprofAddr)
		slog.Info("pprofが有効になっています", slog.String("addr", pprofSrv.Addr))
		pprofDone = make(chan struct{})
		go func() {
			defer close(pprofDone)
			if err := servePprof(ctx, pprofSrv); err != nil {
				slog.Error("pprofを起動できません", slog.Any("error", err))
			}
		}()
	}

	startedAt := time.Now().UTC()
	logHub := admin.NewLogHub(0)
	slog.SetDefault(slog.New(admin.NewTeeHandler(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		AddSource: true,
		Level:     LogLevel{},
	}), logHub)))
	_ = godotenv.Load()

	config, err := components.LoadConfig("gobot.yml")
	if err != nil {
		return fmt.Errorf("設定ファイルを読み込めません: %w", err)
	}
	if config.Admin.LogBufferSize > 0 {
		logHub.SetCapacity(config.Admin.LogBufferSize)
	}
	if strings.TrimSpace(config.Admin.LogLevel) != "" {
		if _, err := logHub.SetCaptureLevel(config.Admin.LogLevel); err != nil {
			return fmt.Errorf("管理ログレベル設定が不正です: %w", err)
		}
	}

	if config.Debug.Trace {
		slog.Info("トレースモードが有効になっています")
		generic.PrintDebugInfo = true
	}

	gormDB, err := database.NewDB(config.GormDSN)
	if err != nil {
		return fmt.Errorf("gormとの接続を開けません: %w", err)
	}
	defer func() {
		_ = closeGormDB(gormDB)
	}()

	// c, err := caches.Open(config.Redis...)
	// if err != nil {
	// 	return fmt.Errorf("cacheを開けません: %w", err)
	// }

	// ent schema migration is removed as we use GORM migration in database.NewDB

	if err := i18n.LoadLocales(config.LocaleDir); err != nil {
		return fmt.Errorf("ロケールファイルが読み込めません path=%s: %w", config.LocaleDir, err)
	}

	reg, err := emoji.LoadRegistry(config.EmojiRegistryFile)
	if err != nil {
		return fmt.Errorf("絵文字レジストリを読み込めません path=%s: %w", config.EmojiRegistryFile, err)
	}
	emoji.SetDefaultRegistry(reg)

	component := components.New(ctx, *config, gormDB)
	component.Version = version

	bbsSys, fedRuntime, err := initBBSSystemWithFederation(component, config, gormDB)
	if err != nil {
		slog.Error("BBSシステムの初期化に失敗したためBBSコマンドを無効化します", slog.Any("error", err))
	}

	component.AddCommands(commands.BuildRuntimeCommands(component, bbsSys)...)

	ready := newReadyWaiter()
	var readyShardsMu sync.RWMutex
	readyShards := make(map[int]bool)

	token := os.Getenv("DISCORD_TOKEN")
	if token == "" {
		return fmt.Errorf("DISCORD_TOKEN が空です")
	}
	client, err := disgo.New(token,
		bot.WithCacheConfigOpts(cache.WithCaches(cache.FlagsAll)),
		bot.WithShardManagerConfigOpts(
			sharding.WithAutoScaling(true),
			sharding.WithGatewayConfigOpts(
				gateway.WithAutoReconnect(true),
				gateway.WithIntents(gateway.IntentsGuild.Remove(gateway.IntentGuildPresences, gateway.IntentGuildMembers), gateway.IntentMessageContent),
				gateway.WithLogger(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
					AddSource: true,
					Level:     slog.LevelInfo,
				}))),
			),
		),
		bot.WithRestClientConfigOpts(
			rest.WithUserAgent(fmt.Sprintf("DiscordBot (%s, %s)", disgo.GitHub, disgo.Version)),
			rest.WithRateLimiterConfigOpts(
				rest.WithRateLimiterLogger(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
					AddSource: true,
					Level:     slog.LevelInfo,
				}))),
			),
		),
		bot.WithEventManagerConfigOpts(
			bot.WithAsyncEventsEnabled(),
			bot.WithListeners(
				bot.NewListenerFunc(func(_ *events.Ready) {
					ready.Signal()
				}),
				bot.NewListenerFunc(func(e *events.GuildsReady) {
					readyShardsMu.Lock()
					readyShards[e.ShardID()] = true
					readyShardsMu.Unlock()
				}),
			),
		),
	)
	if err != nil {
		return fmt.Errorf("クライアントを作成できません: %w", err)
	}

	var shardManagerOpened bool
	defer func() {
		if shardManagerOpened {
			closeDiscordClient(client)
		}
	}()

	defer func() {
		cancel()
		component.WaitSchedulers()
	}()

	if err := component.Initialize(client); err != nil {
		return fmt.Errorf("コンポーネントを初期化できません: %w", err)
	}

	var adminDone chan struct{}
	defer func() {
		cancel()
		if adminDone != nil {
			<-adminDone
		}
	}()
	if config.Admin.Enabled {
		guildsReadyFn := func() bool {
			if client == nil || client.Caches == nil || client.ShardManager == nil {
				return false
			}
			if client.Caches.UnreadyGuildsLen() > 0 || len(client.Caches.UnavailableGuildIDs()) > 0 {
				return false
			}
			readyShardsMu.RLock()
			defer readyShardsMu.RUnlock()
			shardCount := 0
			for shard := range client.ShardManager.Shards() {
				shardCount++
				if shard.Status() != gateway.StatusReady || !readyShards[shard.ShardID()] {
					return false
				}
			}
			return shardCount > 0
		}
		adminSrv, adminErr := initAdminServer(component, config, gormDB, client, bbsSys, logHub, version, startedAt, guildsReadyFn)
		if adminErr != nil {
			slog.Error("管理APIサーバーの初期化に失敗したため管理APIを無効化します", slog.Any("error", adminErr))
		} else {
			adminDone = make(chan struct{})
			go func() {
				defer close(adminDone)
				if serveErr := adminSrv.ListenAndServe(ctx); serveErr != nil {
					slog.Error("管理APIサーバーでエラーが発生しました", slog.Any("error", serveErr))
				}
			}()
		}
	}

	var fedWG sync.WaitGroup
	defer func() {
		cancel()
		fedWG.Wait()
	}()
	if fedRuntime != nil {
		if fedRuntime.server != nil {
			fedRuntime.server.SetDiscordClient(client)
		}
		if fedRuntime.callbackServer != nil && fedRuntime.callbackServer.Enabled() {
			fedRuntime.callbackServer.SetOnAuthComplete(func(cbCtx context.Context, req federation.BeginAuthRequest, providerLabel string) {
				if req.ApplicationID == 0 || req.InteractionToken == "" {
					return
				}
				upd := discordsync.RenderFederationAuthCompleted(providerLabel, req.ContinueCustomID, req.Locale)
				if _, uErr := client.Rest.UpdateInteractionResponse(req.ApplicationID, req.InteractionToken, upd, rest.WithCtx(cbCtx)); uErr != nil {
					slog.Warn("BBSフェデレーション連携完了メッセージの更新に失敗しました",
						slog.String("provider_key", req.ProviderKey),
						slog.Any("user_id", req.UserID),
						slog.Any("error", uErr),
					)
				}
			})
		}
		if fedRuntime.httpServer != nil {
			httpSrv := fedRuntime.httpServer
			fedWG.Go(func() {
				if serveErr := httpSrv.ListenAndServe(ctx); serveErr != nil {
					slog.Error("BBSフェデレーションHTTPサーバーでエラーが発生しました", slog.Any("error", serveErr))
				}
			})
		}
	}

	if err := client.OpenShardManager(ctx); err != nil {
		return fmt.Errorf("discord ゲートウェイを開けません: %w", err)
	}
	shardManagerOpened = true

	if err := ready.Wait(ctx); err != nil {
		slog.Info("Bot is shutting down before ready", slog.Any("error", err))
		return nil
	}
	slog.Info("bots are now ready")

	if fedRuntime != nil {
		for _, sub := range fedRuntime.subscribers {
			s := sub
			fedWG.Go(func() {
				s.Run(ctx, client)
			})
		}
	}

	// set default webhook
	discordutil.WebhookDefaultName = "gobot-webhook"
	self, ok := client.Caches.SelfUser()
	if !ok {
		return fmt.Errorf("cannot cache self user")
	}
	if avatarURL, err := url.Parse(self.EffectiveAvatarURL(discord.WithFormat(discord.FileFormatPNG))); err == nil {
		resp, err := http.Get(avatarURL.String())
		if err != nil {
			return fmt.Errorf("error on get: %w", err)
		}
		defer func() {
			if err := resp.Body.Close(); err != nil {
				slog.Error("error on close response body", slog.Any("error", err))
			}
		}()
		buf, err := io.ReadAll(resp.Body)
		if err != nil {
			return fmt.Errorf("error on read all: %w", err)
		}
		discordutil.WebhookDefaultAvatar = discord.NewIconRaw(discord.IconTypePNG, buf)
	}

	slog.Info("Bot is now running")
	<-ctx.Done()
	slog.Info("Bot is shutting down")

	return nil
}

func initAdminServer(
	component *components.Components,
	config *components.Config,
	gormDB *database.DB,
	client *bot.Client,
	bbsSys *bbsCmd.System,
	logHub *admin.LogHub,
	ver string,
	startedAt time.Time,
	guildsReady func() bool,
) (*admin.Server, error) {
	if config == nil {
		return nil, fmt.Errorf("設定が空です")
	}
	var bbsSvc *bbs.Service
	var bbsSync *discordsync.Syncer
	if bbsSys != nil {
		bbsSvc = bbsSys.Service
		bbsSync = bbsSys.Syncer
	}
	return admin.NewServer(admin.ServerDeps{
		Config:      *config,
		AdminConfig: config.Admin,
		DB:          gormDB,
		Components:  component,
		Client:      client,
		BBSService:  bbsSvc,
		BBSSyncer:   bbsSync,
		LogHub:      logHub,
		Version:     ver,
		StartedAt:   startedAt,
		GuildsReady: guildsReady,
	})
}

func initBBSSystem(component *components.Components, config *components.Config, gormDB *database.DB) (*bbsCmd.System, error) {
	sys, _, err := initBBSSystemWithFederation(component, config, gormDB)
	return sys, err
}

func initBBSSystemWithFederation(component *components.Components, config *components.Config, gormDB *database.DB) (*bbsCmd.System, *bbsFederationRuntime, error) {
	if gormDB == nil || gormDB.DB == nil {
		return nil, nil, fmt.Errorf("BBS用のデータベース接続が初期化されていません")
	}
	store := gormstore.New(gormDB.DB)
	secret := os.Getenv("BBS_SECRET_KEY")
	if secret == "" {
		secret = config.BBS.SecretKey
	}
	var secretBytes []byte
	if secret != "" {
		secretBytes = []byte(secret)
	} else {
		var rnd [32]byte
		if _, err := rand.Read(rnd[:]); err != nil {
			return nil, nil, fmt.Errorf("BBSシステムシークレットの乱数生成に失敗しました: %w", err)
		}
		persisted, err := store.GetOrCreateSystemSecret(context.Background(), "default_hmac_secret", rnd[:])
		if err != nil {
			return nil, nil, fmt.Errorf("BBSシステムシークレットの取得・保存に失敗しました: %w", err)
		}
		if len(persisted) == 0 {
			return nil, nil, fmt.Errorf("BBSシステムシークレットが空です")
		}
		secretBytes = persisted
		slog.Warn("BBS_SECRET_KEY and config.bbs.secret_key are empty; using DB-persisted auto-generated key (recommend configuring fixed secret)",
			slog.String("hint", hex.EncodeToString(secretBytes[:min(4, len(secretBytes))])))
	}

	seenOps := make(map[snowflake.ID]struct{}, len(config.BBS.Operators)+len(config.Debug.DebugUsers))
	var operators []snowflake.ID
	for _, id := range append(append([]snowflake.ID(nil), config.BBS.Operators...), config.Debug.DebugUsers...) {
		if id == 0 {
			continue
		}
		if _, ok := seenOps[id]; !ok {
			seenOps[id] = struct{}{}
			operators = append(operators, id)
		}
	}

	policyCfg := bbs.PolicyConfig{
		Version:          config.BBS.PolicyVersion,
		TermsURL:         config.BBS.TermsURL,
		GuidelinesURL:    config.BBS.GuidelinesURL,
		PrivacyPolicyURL: config.BBS.PrivacyPolicyURL,
	}
	if err := bbs.ValidatePolicyConfig(policyCfg); err != nil {
		return nil, nil, fmt.Errorf("BBSポリシー設定が不正です: %w", err)
	}
	registry := bbs.NewProviderRegistry(bbs.DefaultProviderKey)
	registry.Register(store)
	identity := bbs.NewIdentityGenerator(secretBytes)
	policy := bbs.NewPolicyManager(policyCfg)
	svc := bbs.NewService(registry, store, identity, policy, operators)
	capDefs := make([]bbs.CapDefinition, 0, len(config.BBS.Caps))
	for _, c := range config.BBS.Caps {
		capDefs = append(capDefs, bbs.CapDefinition{
			ID:             c.ID,
			Name:           c.Name,
			Description:    c.Description,
			Users:          c.Users,
			GrantOperators: c.GrantOperators,
		})
	}
	if err := svc.LoadOrSeedAdminCaps(context.Background(), capDefs); err != nil {
		return nil, nil, fmt.Errorf("BBSキャップ設定が不正です: %w", err)
	}
	slipEvents := make([]bbs.SlipEventDefinition, 0, len(config.BBS.SlipEvents))
	for _, ev := range config.BBS.SlipEvents {
		slipEvents = append(slipEvents, bbs.SlipEventDefinition{
			ID:        ev.ID,
			Label:     ev.Label,
			StartDate: ev.StartDate,
			EndDate:   ev.EndDate,
			Mode:      bbs.SlipEventMode(ev.Mode),
		})
	}
	if err := svc.LoadOrSeedSlipEvents(context.Background(), slipEvents); err != nil {
		return nil, nil, fmt.Errorf("BBS SLIPイベント設定が不正です: %w", err)
	}
	syncer := discordsync.NewSyncer(svc)
	syncer.CanSendDM = func(ctx context.Context, uid snowflake.ID) bool {
		return discordsync.CanSendDMToUser(ctx, gormDB, uid)
	}
	syncer.UserLocale = func(ctx context.Context, uid snowflake.ID) discord.Locale {
		return discordsync.ResolveUserLocaleFromDB(ctx, gormDB, uid)
	}
	if component != nil {
		syncer.GuildLocale = component.GuildLocaleOverride
		component.RegisterGuildLocaleChangeHook(func(ctx context.Context, client *bot.Client, guildID snowflake.ID, resolvedLocale discord.Locale) {
			if client == nil {
				return
			}
			syncer.ScheduleRefreshGuildBoardGuides(component.Ctx(), client, guildID, resolvedLocale)
		})
	}

	fedRuntime, err := initBBSFederation(config.BBS.Federation, store, registry, svc, syncer, secretBytes)
	if err != nil {
		return nil, nil, err
	}

	sys := bbsCmd.NewSystem(component, svc, syncer, config.BBS.OperatorLogChannel)
	if fedRuntime != nil && fedRuntime.callbackServer != nil && fedRuntime.callbackServer.Enabled() {
		sys.FederationAuth = &bbsFederationAuthAdapter{cb: fedRuntime.callbackServer}
	}
	return sys, fedRuntime, nil
}

type bbsFederationRuntime struct {
	httpServer     *federation.HTTPServer
	server         *federation.Server
	callbackServer *federation.CallbackServer
	subscribers    []*federation.Subscriber
}

type bbsFederationAuthAdapter struct {
	cb *federation.CallbackServer
}

func (a *bbsFederationAuthAdapter) Enabled() bool {
	return a != nil && a.cb != nil && a.cb.Enabled()
}

func (a *bbsFederationAuthAdapter) BeginUserAuth(
	ctx context.Context,
	providerKey string,
	userID, appID snowflake.ID,
	interactionToken, continueCustomID string,
	locale discord.Locale,
) (string, string, error) {
	if a == nil || a.cb == nil {
		return "", "", bbs.ErrFederationReadOnly
	}
	return a.cb.BeginUserAuth(ctx, federation.BeginAuthRequest{
		ProviderKey:      providerKey,
		UserID:           userID,
		ApplicationID:    appID,
		InteractionToken: interactionToken,
		ContinueCustomID: continueCustomID,
		Locale:           locale,
	})
}

func initBBSFederation(
	fedCfg components.ConfigBBSFederation,
	store bbs.Store,
	registry *bbs.ProviderRegistry,
	svc *bbs.Service,
	syncer *discordsync.Syncer,
	secretBytes []byte,
) (*bbsFederationRuntime, error) {
	runtime := &bbsFederationRuntime{}

	var cipher *federation.TokenCipher
	if fedCfg.Client.Enabled || len(fedCfg.Remotes) > 0 {
		var err error
		cipher, err = federation.NewTokenCipher(secretBytes)
		if err != nil {
			return nil, fmt.Errorf("BBSフェデレーション暗号化キーの初期化に失敗しました: %w", err)
		}
	}

	if fedCfg.Server.Enabled {
		peers := make([]federation.PeerConfig, 0, len(fedCfg.Server.Peers))
		for _, p := range fedCfg.Server.Peers {
			peers = append(peers, federation.PeerConfig{
				ID:              p.ID,
				Name:            p.Name,
				Token:           p.Token,
				AllowWrite:      p.AllowWrite,
				AllowReport:     p.AllowReport,
				AllowCaps:       p.AllowCaps,
				RedirectURIs:    p.RedirectURIs,
				AllowedBoardIDs: p.AllowedBoardIDs,
				SlipLabel:       p.SlipLabel,
			})
		}
		srvCfg := federation.ServerConfig{
			Enabled:        true,
			PublicURL:      fedCfg.Server.PublicURL,
			BasePath:       fedCfg.Server.BasePath,
			TrustedProxies: fedCfg.TrustedProxies,
			BufferSize:     fedCfg.Server.EventBufferSize,
			AccessTTL:      time.Duration(fedCfg.Server.AccessTokenTTLMinutes) * time.Minute,
			RefreshTTL:     time.Duration(fedCfg.Server.RefreshTokenTTLDays) * 24 * time.Hour,
			OAuth: federation.OAuthConfig{
				ClientID:     fedCfg.Server.OAuth.ClientID,
				ClientSecret: fedCfg.Server.OAuth.ClientSecret,
			},
			Peers: peers,
		}
		hub := federation.NewEventHub(srvCfg.BufferSize)
		svc.SetEventSink(hub)
		fedSrv, err := federation.NewServer(federation.ServerDeps{
			Config:  srvCfg,
			Service: svc,
			Syncer:  syncer,
			Hub:     hub,
		})
		if err != nil {
			return nil, fmt.Errorf("BBSフェデレーションサーバーの初期化に失敗しました: %w", err)
		}
		runtime.server = fedSrv
	}

	if fedCfg.Client.Enabled {
		cliCfg := federation.ClientConfig{
			Enabled:        true,
			PublicURL:      fedCfg.Client.PublicURL,
			BasePath:       fedCfg.Client.BasePath,
			TrustedProxies: fedCfg.TrustedProxies,
		}
		cbSrv, err := federation.NewCallbackServer(federation.CallbackServerDeps{
			Config: cliCfg,
			Store:  store,
			Cipher: cipher,
		})
		if err != nil {
			return nil, fmt.Errorf("BBSフェデレーションコールバックサーバーの初期化に失敗しました: %w", err)
		}
		runtime.callbackServer = cbSrv
	}

	if runtime.server != nil || (runtime.callbackServer != nil && runtime.callbackServer.Enabled()) {
		httpSrv, err := federation.NewHTTPServer(fedCfg.ListenAddr, runtime.server, runtime.callbackServer)
		if err != nil {
			return nil, fmt.Errorf("BBSフェデレーションHTTPサーバーの初期化に失敗しました: %w", err)
		}
		runtime.httpServer = httpSrv
	}

	seenRemotes := make(map[string]struct{}, len(fedCfg.Remotes))
	for _, r := range fedCfg.Remotes {
		cleanKey := strings.TrimSpace(r.Key)
		if _, dup := seenRemotes[cleanKey]; dup {
			return nil, fmt.Errorf("BBSフェデレーションリモートキーが重複しています: %q", cleanKey)
		}
		seenRemotes[cleanKey] = struct{}{}

		remCfg := federation.RemoteConfig{
			Key:      r.Key,
			Label:    r.Label,
			BaseURL:  r.BaseURL,
			PeerID:   r.PeerID,
			Token:    r.Token,
			ReadOnly: r.ReadOnly,
			CacheTTL: time.Duration(r.CacheTTLSeconds) * time.Second,
			Timeout:  time.Duration(r.TimeoutSeconds) * time.Second,
		}
		rp, err := federation.NewRemoteProvider(federation.RemoteProviderDeps{
			Config:          remCfg,
			Store:           store,
			Cipher:          cipher,
			CallbackEnabled: runtime.callbackServer != nil && runtime.callbackServer.Enabled(),
		})
		if err != nil {
			return nil, fmt.Errorf("BBSフェデレーションリモート %q の初期化に失敗しました: %w", r.Key, err)
		}
		registry.Register(rp)
		if runtime.callbackServer != nil {
			runtime.callbackServer.RegisterRemote(rp)
		}
		runtime.subscribers = append(runtime.subscribers, federation.NewSubscriber(rp, svc, syncer))
	}

	return runtime, nil
}
