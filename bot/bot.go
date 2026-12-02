package bot

import (
	"context"
	"fmt"
	"html"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/inefficientworker/autora/config"
	"github.com/inefficientworker/autora/oci"
	"github.com/inefficientworker/autora/store"

	tgbot "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
	"golang.org/x/net/proxy"
)

// TaskStore defines task persistence methods consumed by the Telegram bot.
type TaskStore interface {
	CreateTask(ctx context.Context, task *store.Task) (*store.Task, error)
	GetTask(ctx context.Context, id int64) (*store.Task, error)
	ListTasks(ctx context.Context) ([]*store.Task, error)
	DeleteTask(ctx context.Context, id int64) error
}

// TaskScheduler defines scheduler operations triggered by bot handlers.
type TaskScheduler interface {
	AddTask(task *store.Task) error
	PauseTask(ctx context.Context, id int64) error
	ResumeTask(ctx context.Context, id int64) error
	DeleteTask(ctx context.Context, id int64) error
	TriggerNow(ctx context.Context, id int64) error
}

// OCIManager defines OCI operations used by the bot wizard and profile checks.
type OCIManager interface {
	Profiles() []string
	ProfileDefaults(name string) (oci.ProfileDefaults, error)
	TestProfile(ctx context.Context, name string) (oci.ProfileTestResult, error)
	ListAvailabilityDomains(ctx context.Context, profile, compartmentID string) ([]string, error)
	ListSubnets(ctx context.Context, profile, compartmentID string) ([]oci.SubnetInfo, error)
	ListImages(ctx context.Context, profile, compartmentID, shape string) ([]oci.ImageInfo, error)
}

type telegramAPI interface {
	SendMessage(ctx context.Context, params *tgbot.SendMessageParams) (*models.Message, error)
	EditMessageText(ctx context.Context, params *tgbot.EditMessageTextParams) (*models.Message, error)
}

// Bot wraps the Telegram Bot API, command handlers, wizard state, and success notifications.
type Bot struct {
	tg        *tgbot.Bot
	api       telegramAPI
	store     TaskStore
	scheduler TaskScheduler
	oci       OCIManager
	loc       *time.Location
	logger    *slog.Logger
	allowed   map[int64]struct{}

	wizMu    sync.Mutex
	sessions map[int64]*wizardSession
}

// New initializes a Telegram Bot instance with whitelist middleware and optional proxy.
func New(
	cfg config.TelegramConfig,
	st TaskStore,
	sched TaskScheduler,
	ociMgr OCIManager,
	loc *time.Location,
	logger *slog.Logger,
) (*Bot, error) {
	if loc == nil {
		loc = time.Local
	}
	if logger == nil {
		logger = slog.Default()
	}

	allowed := make(map[int64]struct{}, len(cfg.AllowedUserIDs))
	for _, id := range cfg.AllowedUserIDs {
		allowed[id] = struct{}{}
	}

	b := &Bot{
		store:     st,
		scheduler: sched,
		oci:       ociMgr,
		loc:       loc,
		logger:    logger,
		allowed:   allowed,
		sessions:  make(map[int64]*wizardSession),
	}

	opts := []tgbot.Option{
		tgbot.WithMiddlewares(authMiddleware(allowed, logger)),
		tgbot.WithDefaultHandler(b.handleMessage),
		tgbot.WithErrorsHandler(func(err error) {
			logger.Warn("telegram bot error", "error", err)
		}),
	}

	if cfg.ProxyURL != "" {
		httpClient, err := buildHTTPClient(cfg.ProxyURL)
		if err != nil {
			return nil, fmt.Errorf("configuring telegram proxy: %w", err)
		}
		opts = append(opts, tgbot.WithHTTPClient(30*time.Second, httpClient))
	}

	tg, err := tgbot.New(cfg.Token, opts...)
	if err != nil {
		return nil, fmt.Errorf("creating telegram bot: %w", err)
	}
	b.tg = tg
	b.api = tg
	return b, nil
}

// Start registers bot command hints, starts periodic wizard cleanup, and runs long polling until ctx is cancelled.
func (b *Bot) Start(ctx context.Context) {
	_, err := b.tg.SetMyCommands(ctx, &tgbot.SetMyCommandsParams{
		Commands: []models.BotCommand{
			{Command: "start", Description: "主菜单与使用说明"},
			{Command: "new", Description: "创建新的定时开机任务"},
			{Command: "list", Description: "查看与管理所有任务"},
			{Command: "profiles", Description: "查看与测试 OCI 账号配置"},
			{Command: "cancel", Description: "取消当前向导操作"},
			{Command: "help", Description: "查看帮助信息"},
		},
	})
	if err != nil {
		b.logger.Warn("failed to set telegram bot commands", "error", err)
	}

	cleanupDone := make(chan struct{})
	go func() {
		defer close(cleanupDone)
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				b.cleanupExpiredSessions()
			}
		}
	}()

	b.logger.Info("telegram bot polling started")
	b.tg.Start(ctx)
	<-cleanupDone
}

// NotifySuccess sends a formatted HTML launch success notification to the task's chat.
func (b *Bot) NotifySuccess(ctx context.Context, task *store.Task, result *oci.LaunchResult) {
	if b.api == nil || task == nil || result == nil {
		return
	}
	text := FormatSuccessMessage(task, result, b.loc)
	sendCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()

	if _, err := b.api.SendMessage(sendCtx, &tgbot.SendMessageParams{
		ChatID:    task.ChatID,
		Text:      text,
		ParseMode: models.ParseModeHTML,
	}); err != nil {
		b.logger.Error("failed to send launch success telegram notification",
			"task_id", task.ID,
			"chat_id", task.ChatID,
			"error", err,
		)
	}
}

// FormatSuccessMessage renders a clean HTML Telegram notification for a launched instance.
func FormatSuccessMessage(task *store.Task, result *oci.LaunchResult, loc *time.Location) string {
	if loc == nil {
		loc = time.Local
	}
	pubIP := result.PublicIP
	if pubIP == "" {
		pubIP = "分配中（请在控制台查看）"
	}
	privIP := result.PrivateIP
	if privIP == "" {
		privIP = "-"
	}
	ad := result.AvailabilityDomain
	if ad == "" {
		ad = task.LaunchedAD
	}

	var specDesc string
	if oci.IsFlexShape(task.InstanceSpec.Shape) {
		specDesc = fmt.Sprintf("%s (%.0f OCPU / %.0f GB / %d GB Boot)",
			task.InstanceSpec.Shape,
			task.InstanceSpec.OCPUs,
			task.InstanceSpec.MemoryInGBs,
			task.InstanceSpec.BootVolumeSizeGB,
		)
	} else {
		specDesc = fmt.Sprintf("%s (%d GB Boot)", task.InstanceSpec.Shape, task.InstanceSpec.BootVolumeSizeGB)
	}

	var sb strings.Builder
	sb.WriteString("🎉 <b>OCI 实例开机成功！</b>\n\n")
	fmt.Fprintf(&sb, "📌 <b>任务：</b>%s (#%d)\n", html.EscapeString(task.Name), task.ID)
	fmt.Fprintf(&sb, "☁️ <b>Profile：</b><code>%s</code>\n", html.EscapeString(task.InstanceSpec.Profile))
	fmt.Fprintf(&sb, "📍 <b>可用区：</b><code>%s</code>\n", html.EscapeString(ad))
	fmt.Fprintf(&sb, "💻 <b>规格：</b><code>%s</code>\n", html.EscapeString(specDesc))
	fmt.Fprintf(&sb, "🆔 <b>实例 OCID：</b>\n<code>%s</code>\n", html.EscapeString(result.InstanceID))
	fmt.Fprintf(&sb, "🌐 <b>公网 IP：</b><code>%s</code>\n", html.EscapeString(pubIP))
	if result.IPv6 != "" {
		fmt.Fprintf(&sb, "🌍 <b>IPv6：</b><code>%s</code>\n", html.EscapeString(result.IPv6))
	} else if task.InstanceSpec.AssignIPv6 {
		sb.WriteString("🌍 <b>IPv6：</b><code>分配中（请在控制台查看）</code>\n")
	}
	fmt.Fprintf(&sb, "🔒 <b>私网 IP：</b><code>%s</code>\n", html.EscapeString(privIP))
	fmt.Fprintf(&sb, "🔁 <b>总尝试次数：</b>%d\n", task.AttemptCount)
	fmt.Fprintf(&sb, "🕒 <b>成功时间：</b>%s", time.Now().In(loc).Format("2006-01-02 15:04:05 MST"))
	return sb.String()
}

func authMiddleware(allowed map[int64]struct{}, logger *slog.Logger) tgbot.Middleware {
	return func(next tgbot.HandlerFunc) tgbot.HandlerFunc {
		return func(ctx context.Context, b *tgbot.Bot, update *models.Update) {
			user := extractUpdateUser(update)
			if user == nil {
				return
			}
			if _, ok := allowed[user.ID]; !ok {
				if logger != nil {
					logger.Warn("unauthorized telegram user ignored",
						"user_id", user.ID,
						"username", user.Username,
					)
				}
				return
			}
			next(ctx, b, update)
		}
	}
}

func extractUpdateUser(update *models.Update) *models.User {
	if update == nil {
		return nil
	}
	if u := update.EffectiveUser(); u != nil {
		return u
	}
	if update.Message != nil && update.Message.From != nil {
		return update.Message.From
	}
	return nil
}

func buildHTTPClient(proxyURL string) (*http.Client, error) {
	u, err := url.Parse(proxyURL)
	if err != nil {
		return nil, err
	}

	transport := &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   15 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout: 15 * time.Second,
	}

	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		transport.Proxy = http.ProxyURL(u)
	case "socks5", "socks5h":
		dialer, err := proxy.FromURL(u, proxy.Direct)
		if err != nil {
			return nil, fmt.Errorf("building socks5 dialer: %w", err)
		}
		if ctxDialer, ok := dialer.(proxy.ContextDialer); ok {
			transport.DialContext = ctxDialer.DialContext
		} else {
			transport.DialContext = func(_ context.Context, network, addr string) (net.Conn, error) {
				return dialer.Dial(network, addr)
			}
		}
	default:
		return nil, fmt.Errorf("unsupported proxy scheme %q", u.Scheme)
	}

	return &http.Client{
		Transport: transport,
		Timeout:   60 * time.Second,
	}, nil
}
