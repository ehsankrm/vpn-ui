package service

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mhsanaei/3x-ui/v2/config"
	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
	"github.com/mhsanaei/3x-ui/v2/util/common"
	"github.com/mhsanaei/3x-ui/v2/web/global"
	"github.com/mhsanaei/3x-ui/v2/web/locale"
	"github.com/mhsanaei/3x-ui/v2/web/websocket"
	"github.com/mhsanaei/3x-ui/v2/xray"

	"github.com/google/uuid"
	"github.com/mymmrac/telego"
	"github.com/mymmrac/telego/telegoapi"
	th "github.com/mymmrac/telego/telegohandler"
	tu "github.com/mymmrac/telego/telegoutil"
	"github.com/skip2/go-qrcode"
	"github.com/valyala/fasthttp"
	socksproxy "golang.org/x/net/proxy"
)

var (
	bot *telego.Bot

	// botCancel stores the function to cancel the context, stopping Long Polling gracefully.
	botCancel context.CancelFunc
	botRunCtx context.Context
	// tgBotMutex protects concurrent access to botCancel variable
	tgBotMutex sync.Mutex
	// botWG waits for the OnReceive Long Polling goroutine to finish.
	botWG sync.WaitGroup

	botHandler  *th.BotHandler
	adminIds    []int64
	isRunning   bool
	hostname    string
	hashStorage *global.HashStorage

	// Performance improvements

	// Simple cache for frequently accessed data
	statusCache struct {
		data      *Status
		timestamp time.Time
		mutex     sync.RWMutex
	}

	serverStatsCache struct {
		data      string
		timestamp time.Time
		mutex     sync.RWMutex
	}
)

type telegramUserSelection struct {
	requestID int32
	email     string
}

type telegramClientDraft struct {
	groupIDs []int
	model.Client
	token               string
	trojanPassword      string
	shadowsocksPassword string
}

// LoginStatus represents the result of a login attempt.
type LoginStatus byte

// Login status constants
const (
	LoginSuccess        LoginStatus = 1        // Login was successful
	LoginFail           LoginStatus = 0        // Login failed
	EmptyTelegramUserID             = int64(0) // Default value for empty Telegram user ID
)

// Tgbot provides business logic for Telegram bot integration.
// It handles bot commands, user interactions, and status reporting via Telegram.
type Tgbot struct {
	inboundService InboundService
	settingService SettingService
	serverService  ServerService
	xrayService    XrayService
	lastStatus     *Status
	draft          *telegramClientDraft
	userStates     map[int64]string
	userSelections map[int64]telegramUserSelection
}

// formatMessageTime uses the same default zone as the panel scheduler.
func (t *Tgbot) formatMessageTime(value time.Time) string {
	location, err := t.settingService.GetTimeLocation()
	if err != nil {
		location = time.Local
	}
	return value.In(location).Format("2006-01-02 15:04:05 -07:00")
}

// NewTgbot creates a new Tgbot instance.
func (t *Tgbot) NewTgbot() *Tgbot {
	return new(Tgbot)
}

// I18nBot retrieves a localized message for the bot interface.
func (t *Tgbot) I18nBot(name string, params ...string) string {
	return locale.I18n(locale.Bot, name, params...)
}

// GetHashStorage returns the hash storage instance for callback queries.
func (t *Tgbot) GetHashStorage() *global.HashStorage {
	return hashStorage
}

// getCachedStatus returns cached server status if it's fresh enough (less than 5 seconds old)
func (t *Tgbot) getCachedStatus() (*Status, bool) {
	statusCache.mutex.RLock()
	defer statusCache.mutex.RUnlock()

	if statusCache.data != nil && time.Since(statusCache.timestamp) < 5*time.Second {
		return statusCache.data, true
	}
	return nil, false
}

// setCachedStatus updates the status cache
func (t *Tgbot) setCachedStatus(status *Status) {
	statusCache.mutex.Lock()
	defer statusCache.mutex.Unlock()

	statusCache.data = status
	statusCache.timestamp = time.Now()
}

// getCachedServerStats returns cached server stats if it's fresh enough (less than 10 seconds old)
func (t *Tgbot) getCachedServerStats() (string, bool) {
	serverStatsCache.mutex.RLock()
	defer serverStatsCache.mutex.RUnlock()

	if serverStatsCache.data != "" && time.Since(serverStatsCache.timestamp) < 10*time.Second {
		return serverStatsCache.data, true
	}
	return "", false
}

// setCachedServerStats updates the server stats cache
func (t *Tgbot) setCachedServerStats(stats string) {
	serverStatsCache.mutex.Lock()
	defer serverStatsCache.mutex.Unlock()

	serverStatsCache.data = stats
	serverStatsCache.timestamp = time.Now()
}

// Start initializes and starts the Telegram bot with the provided translation files.
func (t *Tgbot) Start(i18nFS embed.FS) error {
	StopBot()
	// Initialize localizer
	err := locale.InitLocalizer(i18nFS, &t.settingService)
	if err != nil {
		return err
	}

	// Initialize hash storage to store callback queries
	hashStorage = global.NewHashStorage(20 * time.Minute)

	t.SetHostname()

	// Get Telegram bot token
	tgBotToken, err := t.settingService.GetTgBotToken()
	if err != nil || tgBotToken == "" {
		logger.Warning("Failed to get Telegram bot token:", err)
		return err
	}

	// Get Telegram bot chat ID(s)
	tgBotID, err := t.settingService.GetTgBotChatId()
	if err != nil {
		logger.Warning("Failed to get Telegram bot chat ID:", err)
		return err
	}

	parsedAdminIds := make([]int64, 0)
	// Parse admin IDs from comma-separated string
	if tgBotID != "" {
		for _, adminID := range strings.Split(tgBotID, ",") {
			id, err := strconv.ParseInt(adminID, 10, 64)
			if err != nil {
				logger.Warning("Failed to parse admin ID from Telegram bot chat ID:", err)
				return err
			}
			parsedAdminIds = append(parsedAdminIds, int64(id))
		}
	}
	tgBotMutex.Lock()
	adminIds = parsedAdminIds
	tgBotMutex.Unlock()

	// Get Telegram bot proxy URL
	tgBotProxy, err := t.settingService.GetTgBotProxy()
	if err != nil {
		logger.Warning("Failed to get Telegram bot proxy URL:", err)
	}

	// Get Telegram bot API server URL
	tgBotAPIServer, err := t.settingService.GetTgBotAPIServer()
	if err != nil {
		logger.Warning("Failed to get Telegram bot API server URL:", err)
	}

	// Create new Telegram bot instance
	newBot, err := t.NewBot(tgBotToken, tgBotProxy, tgBotAPIServer)
	if err != nil {
		logger.Error("Failed to initialize Telegram bot API:", err)
		return err
	}

	tgBotMutex.Lock()
	bot = newBot
	tgBotMutex.Unlock()
	t.trySetBotCommands(newBot, parsedAdminIds...)

	// Start receiving Telegram bot messages
	tgBotMutex.Lock()
	alreadyRunning := isRunning || botCancel != nil
	tgBotMutex.Unlock()
	if !alreadyRunning {
		logger.Info("Telegram bot receiver started")
		t.OnReceive()
	}

	return nil
}

func (t *Tgbot) trySetBotCommands(bot *telego.Bot, adminChats ...int64) {
	defer func() {
		if r := recover(); r != nil {
			logger.Warning("Failed to register bot commands (Telegram may be rate-limiting); bot will continue without them:", r)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := bot.SetMyCommands(ctx, &telego.SetMyCommandsParams{
		Scope: &telego.BotCommandScopeAllPrivateChats{Type: telego.ScopeTypeAllPrivateChats},
		Commands: []telego.BotCommand{
			{Command: "start", Description: t.I18nBot("tgbot.commands.startDesc")},
			{Command: "help", Description: t.I18nBot("tgbot.commands.helpDesc")},
			{Command: "status", Description: t.I18nBot("tgbot.commands.statusDesc")},
			{Command: "id", Description: t.I18nBot("tgbot.commands.idDesc")},
		},
	})
	if err != nil {
		logger.Warning("Failed to set bot commands:", err)
	}
	menuCtx, cancelMenu := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelMenu()
	if err := bot.SetChatMenuButton(menuCtx, &telego.SetChatMenuButtonParams{
		MenuButton: &telego.MenuButtonCommands{Type: telego.ButtonTypeCommands},
	}); err != nil {
		logger.Warning("Failed to set the Telegram commands menu button:", err)
	}
	for _, chatID := range adminChats {
		if chatID <= 0 || menuCtx.Err() != nil {
			continue
		}
		if err := repairTelegramChatMenu(menuCtx, bot, chatID); err != nil {
			logger.Warning("Failed to verify or repair the administrator’s Telegram menu:", err)
		}
	}
}

// A previously configured private-chat Web App or menu override takes precedence
// over the default. Repair it for the panel's configured administrator chats.
func repairTelegramChatMenu(ctx context.Context, bot *telego.Bot, chatID int64) error {
	current, err := bot.GetChatMenuButton(ctx, &telego.GetChatMenuButtonParams{ChatID: chatID})
	if err != nil {
		return err
	}
	switch current.(type) {
	case *telego.MenuButtonCommands, *telego.MenuButtonDefault:
		return nil
	default:
		return bot.SetChatMenuButton(ctx, &telego.SetChatMenuButtonParams{
			ChatID: chatID, MenuButton: &telego.MenuButtonCommands{Type: telego.ButtonTypeCommands},
		})
	}
}

// createRobustFastHTTPClient creates a fasthttp.Client with proper connection handling
func (t *Tgbot) createRobustFastHTTPClient(proxyURL *url.URL) (*fasthttp.Client, error) {
	client := &fasthttp.Client{
		// Connection timeouts
		ReadTimeout:                   30 * time.Second,
		WriteTimeout:                  30 * time.Second,
		MaxIdleConnDuration:           60 * time.Second,
		MaxConnDuration:               0, // unlimited, but controlled by MaxIdleConnDuration
		MaxIdemponentCallAttempts:     3,
		ReadBufferSize:                4096,
		WriteBufferSize:               4096,
		MaxConnsPerHost:               100,
		MaxConnWaitTimeout:            10 * time.Second,
		DisableHeaderNamesNormalizing: false,
		DisablePathNormalizing:        false,
		// Retry on connection errors
		RetryIf: func(request *fasthttp.Request) bool {
			// Retry on connection errors for GET requests
			return request.Header.IsGet()
		},
	}

	// Set proxy if provided
	if proxyURL != nil {
		dialer, err := socksproxy.FromURL(proxyURL, &net.Dialer{})
		if err != nil {
			return nil, err
		}
		socksDialer, ok := dialer.(socksproxy.ContextDialer)
		if !ok {
			return nil, errors.New("Telegram SOCKS5 proxy does not support timeouts")
		}
		client.DialTimeout = func(address string, timeout time.Duration) (net.Conn, error) {
			if timeout <= 0 {
				timeout = 10 * time.Second
			}
			ctx, cancel := context.WithTimeout(context.Background(), timeout)
			defer cancel()
			return socksDialer.DialContext(ctx, "tcp", address)
		}
	}

	return client, nil
}

// NewBot creates a new Telegram bot instance with optional proxy and API server settings.
func (t *Tgbot) NewBot(token string, proxyUrl string, apiServerUrl string) (*telego.Bot, error) {
	if strings.HasPrefix(proxyUrl, telegramOutboundPrefix) {
		if _, err := telegramOutboundTag(proxyUrl); err != nil {
			return nil, err
		}
		var err error
		proxyUrl, err = telegramBridgeURL()
		if err != nil {
			return nil, err
		}
	}
	var proxyURL *url.URL
	if proxyUrl != "" {
		var err error
		proxyURL, err = url.Parse(proxyUrl)
		if err != nil || proxyURL.Scheme != "socks5" || proxyURL.Hostname() == "" || proxyURL.Port() == "" {
			return nil, errors.New("invalid Telegram SOCKS5 proxy URL")
		}
	}

	// Validate API server URL if provided
	if apiServerUrl != "" {
		if !strings.HasPrefix(apiServerUrl, "http") {
			logger.Warning("Invalid http(s) URL for API server, using default")
			apiServerUrl = ""
		} else {
			_, err := url.Parse(apiServerUrl)
			if err != nil {
				logger.Warningf("Can't parse API server URL, using default: %v", err)
				apiServerUrl = ""
			}
		}
	}

	// Create robust fasthttp client
	client, err := t.createRobustFastHTTPClient(proxyURL)
	if err != nil {
		return nil, err
	}

	// Build bot options
	var options []telego.BotOption
	options = append(options, telego.WithFastHTTPClient(client))

	if apiServerUrl != "" {
		options = append(options, telego.WithAPIServer(apiServerUrl))
	}

	return telego.NewBot(token, options...)
}

// IsRunning checks if the Telegram bot is currently running.
func (t *Tgbot) IsRunning() bool {
	tgBotMutex.Lock()
	defer tgBotMutex.Unlock()
	return isRunning
}

// SetHostname sets the hostname for the bot.
func (t *Tgbot) SetHostname() {
	host, err := os.Hostname()
	if err != nil {
		logger.Error("get hostname error:", err)
		hostname = ""
		return
	}
	hostname = host
}

// Stop safely stops the Telegram bot's Long Polling operation.
// This method now calls the global StopBot function and cleans up other resources.
func (t *Tgbot) Stop() {
	StopBot()
	logger.Info("Stop Telegram receiver ...")
	tgBotMutex.Lock()
	adminIds = nil
	tgBotMutex.Unlock()
}

// StopBot safely stops the Telegram bot's Long Polling operation by cancelling its context.
// This is the global function called from main.go's signal handler and t.Stop().
func StopBot() {
	// Don't hold the mutex while cancelling/waiting.
	tgBotMutex.Lock()
	cancel := botCancel
	botCancel = nil
	handler := botHandler
	botHandler = nil
	botRunCtx = nil
	isRunning = false
	tgBotMutex.Unlock()

	// Cancel polling before waiting for active handlers: reload must not wait
	// indefinitely while an old handler still depends on the receiver context.
	if cancel != nil {
		cancel()
	}
	if handler != nil {
		ctx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := handler.StopWithContext(ctx); err != nil {
			logger.Warning("Telegram handler shutdown:", err)
		}
		stopCancel()
	}
	if cancel != nil {
		botWG.Wait()
		logger.Info("Telegram bot successfully stopped.")
	}
}

// encodeQuery encodes the query string if it's longer than 64 characters.
func (t *Tgbot) encodeQuery(query string) string {
	// NOTE: we only need to hash for more than 64 chars
	if len(query) <= 64 {
		return query
	}

	return hashStorage.SaveHash(query)
}

// decodeQuery decodes a hashed query string back to its original form.
func (t *Tgbot) decodeQuery(query string) (string, error) {
	if !hashStorage.IsMD5(query) {
		return query, nil
	}

	decoded, exists := hashStorage.GetValue(query)
	if !exists {
		return "", common.NewError("hash not found in storage!")
	}

	return decoded, nil
}

// OnReceive starts the message receiving loop for the Telegram bot.
func (t *Tgbot) OnReceive() {
	params := telego.GetUpdatesParams{
		Timeout: 20, // Reduced timeout to detect connection issues faster
	}
	// Strict singleton: never start a second long-polling loop.
	tgBotMutex.Lock()
	if botCancel != nil || isRunning {
		tgBotMutex.Unlock()
		logger.Warning("TgBot OnReceive called while already running; ignoring.")
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	botCancel = cancel
	botRunCtx = ctx
	receiverBot := bot
	isRunning = true
	// Add to WaitGroup before releasing the lock so StopBot() can't return
	// before this receiver goroutine is accounted for.
	botWG.Add(1)
	tgBotMutex.Unlock()

	// Get updates channel using the context with shorter timeout for better error recovery
	updates, err := receiverBot.UpdatesViaLongPolling(ctx, &params)
	if err != nil {
		cancel()
		tgBotMutex.Lock()
		botCancel = nil
		botRunCtx = nil
		isRunning = false
		tgBotMutex.Unlock()
		botWG.Done()
		logger.Error("Telegram polling failed:", err)
		return
	}
	receiveCtx := ctx
	go func() {
		defer botWG.Done()
		defer func() {
			tgBotMutex.Lock()
			if botRunCtx == ctx {
				botCancel = nil
				botRunCtx = nil
				botHandler = nil
				isRunning = false
			}
			tgBotMutex.Unlock()
		}()
		if ctx.Err() != nil {
			return
		}
		h, err := th.NewBotHandler(receiverBot, updates)
		if err != nil {
			cancel()
			logger.Error("Telegram handler initialization failed:", err)
			return
		}
		tgBotMutex.Lock()
		if ctx.Err() != nil {
			tgBotMutex.Unlock()
			return
		}
		botHandler = h
		tgBotMutex.Unlock()

		var updatesMu sync.Mutex
		drafts := make(map[int64]*telegramClientDraft)
		states := make(map[int64]string)
		selections := make(map[int64]telegramUserSelection)
		campaignPickers := make(map[int64]*telegramCampaignPicker)

		h.HandleMessage(func(ctx *th.Context, message telego.Message) error {
			updatesMu.Lock()
			defer updatesMu.Unlock()
			delete(states, message.Chat.ID)
			delete(selections, message.Chat.ID)
			delete(drafts, message.Chat.ID)
			t.SendMsgToTgbot(message.Chat.ID, t.I18nBot("tgbot.keyboardClosed"), tu.ReplyKeyboardRemove())
			return nil
		}, th.TextEqual(t.I18nBot("tgbot.buttons.closeKeyboard")))

		h.HandleMessage(func(ctx *th.Context, message telego.Message) error {
			updatesMu.Lock()
			defer updatesMu.Unlock()
			if receiveCtx.Err() != nil || message.From == nil || message.Chat.Type != "private" {
				return nil
			}
			delete(states, message.Chat.ID)
			delete(selections, message.Chat.ID)
			delete(drafts, message.Chat.ID)
			t.answerCommand(&message, message.Chat.ID, checkAdmin(message.From.ID))
			return nil
		}, th.AnyCommand())

		h.HandleCallbackQuery(func(ctx *th.Context, query telego.CallbackQuery) error {
			updatesMu.Lock()
			defer updatesMu.Unlock()
			chat := query.Message.GetChat()
			if receiveCtx.Err() != nil || chat.Type != "private" || chat.ID != query.From.ID {
				return nil
			}
			delete(states, chat.ID)
			delete(selections, chat.ID)
			isAdmin := checkAdmin(query.From.ID)
			if query.Data == telegramMainMenu {
				delete(campaignPickers, chat.ID)
				delete(drafts, chat.ID)
				t.sendCallbackAnswerTgBot(query.ID, "")
				t.SendAnswer(chat.ID, t.I18nBot("tgbot.commands.pleaseChoose"), isAdmin)
				return nil
			}
			if t.handleCampaignConfirmation(&query) {
				return nil
			}
			if t.handleCampaignPicker(&query, campaignPickers) {
				return nil
			}
			if query.Data == telegramManagerMenu {
				t.sendCallbackAnswerTgBot(query.ID, "")
				t.showTelegramManager(chat.ID)
				return nil
			}
			if query.Data == telegramBrandAdvertisement {
				t.sendTelegramAdvertisement(&query, t.telegramBrandForChat(chat.ID))
				return nil
			}
			decoded, err := t.decodeQuery(query.Data)
			if email, ok := strings.CutPrefix(decoded, "client_advertisement "); err == nil && ok {
				t.sendTelegramAdvertisement(&query, t.telegramBrandForLinkedClient(chat.ID, email))
				return nil
			}
			draft := drafts[chat.ID]
			draftAction := false
			if err == nil && strings.HasPrefix(decoded, "draft:") {
				token, action, ok := strings.Cut(strings.TrimPrefix(decoded, "draft:"), ":")
				if !ok || draft == nil || draft.token != token {
					t.sendCallbackAnswerTgBot(query.ID, t.I18nBot("tgbot.noQuery"))
					return nil
				}
				draftAction = true
				query.Data = action
				decoded, err = t.decodeQuery(action)
			}
			if err == nil && strings.HasPrefix(decoded, "add_client") {
				if !isAdmin {
					return nil
				}
				switch {
				case decoded == "add_client":
					draft = &telegramClientDraft{token: uuid.NewString()[:12]}
					drafts[chat.ID] = draft
				case !draftAction || (len(draft.groupIDs) == 0 &&
					!strings.HasPrefix(decoded, "add_client_group ")):
					t.sendCallbackAnswerTgBot(query.ID, t.I18nBot("tgbot.noQuery"))
					return nil
				}
			}
			previousDraft, previousStates, previousSelections := t.draft, t.userStates, t.userSelections
			t.draft, t.userStates, t.userSelections = draft, states, selections
			defer func() {
				t.draft, t.userStates, t.userSelections = previousDraft, previousStates, previousSelections
			}()
			t.answerCallback(&query, isAdmin)
			if decoded == "add_client_cancel" || (draft != nil && len(draft.groupIDs) == 0 && decoded != "add_client" && !strings.HasPrefix(decoded, "add_client_group ")) {
				delete(drafts, chat.ID)
			}
			return nil
		}, th.AnyCallbackQueryWithMessage())

		h.HandleMessage(func(ctx *th.Context, message telego.Message) error {
			updatesMu.Lock()
			defer updatesMu.Unlock()
			if receiveCtx.Err() != nil || message.From == nil || message.Chat.Type != "private" {
				return nil
			}
			if t.receiveCampaignPickerMessage(message, campaignPickers) || !checkAdmin(message.From.ID) {
				return nil
			}
			previousDraft, previousStates := t.draft, t.userStates
			t.draft, t.userStates = drafts[message.Chat.ID], states
			defer func() {
				t.draft, t.userStates = previousDraft, previousStates
			}()
			if state := states[message.Chat.ID]; state != "" && t.draft != nil && message.Text != "" {
				t.receiveClientDraftInput(message.Chat.ID, state, message.Text)
				return nil
			}
			if shared := message.UsersShared; shared != nil {
				selection, ok := selections[message.Chat.ID]
				if !ok || int(selection.requestID) != shared.RequestID || len(shared.Users) != 1 {
					t.SendMsgToTgbot(message.Chat.ID, t.I18nBot("tgbot.messages.selectUserFailed"), tu.ReplyKeyboardRemove())
					return nil
				}
				delete(selections, message.Chat.ID)
				needRestart, err := t.assignTelegramAccountUser(selection.email, shared.Users[0].UserID)
				if err != nil {
					t.SendMsgToTgbot(message.Chat.ID, t.I18nBot("tgbot.messages.selectUserFailed"), tu.ReplyKeyboardRemove())
					return nil
				}
				t.notifyPanelClientChange(needRestart)
				t.SendMsgToTgbot(message.Chat.ID, t.I18nBot("tgbot.messages.userSaved"), tu.ReplyKeyboardRemove())
			}
			return nil
		}, th.AnyMessage())

		h.Start()
	}()
}

func (t *Tgbot) receiveClientDraftInput(chatID int64, state, text string) {
	text = strings.TrimSpace(text)
	if state != "awaiting_comment" && (text == "" || t.isSingleWord(text)) {
		keyboard := tu.InlineKeyboard(tu.InlineKeyboardRow(
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.use_default")).WithCallbackData("add_client_default_info"),
		))
		t.SendMsgToTgbot(chatID, t.I18nBot("tgbot.messages.incorrect_input"), keyboard)
		return
	}
	var response string
	switch state {
	case "awaiting_id":
		t.draft.ID, response = text, "received_id"
	case "awaiting_password_tr":
		t.draft.trojanPassword, response = text, "received_password"
	case "awaiting_password_sh":
		t.draft.shadowsocksPassword, response = text, "received_password"
	case "awaiting_email":
		t.draft.Email, response = text, "received_email"
	case "awaiting_comment":
		t.draft.Comment, response = text, "received_comment"
	default:
		return
	}
	delete(t.userStates, chatID)
	inbound, err := t.draftInbound()
	if err != nil {
		t.SendMsgToTgbot(chatID, t.I18nBot("tgbot.answers.getInboundsFailed"))
		return
	}
	description, err := t.BuildInboundClientDataMessage(inbound.Remark, inbound.Protocol)
	if err != nil {
		t.SendMsgToTgbot(chatID, t.I18nBot("tgbot.answers.errorOperation"))
		return
	}
	t.SendMsgToTgbotDeleteAfter(chatID, t.I18nBot("tgbot.messages."+response), 3, tu.ReplyKeyboardRemove())
	t.addClient(chatID, description)
}

// answerCommand processes incoming command messages from Telegram users.
func (t *Tgbot) answerCommand(message *telego.Message, chatId int64, isAdmin bool) {
	msg, onlyMessage := "", false

	command, _, commandArgs := tu.ParseCommand(message.Text)

	// Helper function to handle unknown commands.
	handleUnknownCommand := func() {
		msg += t.I18nBot("tgbot.commands.unknown")
	}

	// Handle the command.
	switch command {
	case "campaign", "append", "confirm", "cancelcampaign", "campaignstatus", "find", "owners", "preview":
		if message.From != nil && message.Chat.Type == "private" && message.From.ID == chatId {
			t.campaignCommand(chatId, command, message)
		}
		return
	case "brand":
		if message.From != nil && message.Chat.Type == "private" && message.From.ID == chatId {
			t.telegramManagerCommand(chatId, message.Text)
		}
		return
	case "wallet":
		if actor, err := telegramManagerActor(database.GetDB(), chatId); err == nil && actor != nil {
			targetID := 0
			if len(commandArgs) > 0 {
				if parsed, convErr := strconv.Atoi(strings.TrimSpace(commandArgs[0])); convErr == nil {
					targetID = parsed
				}
			}
			if text, wErr := FormatWalletCommandText(actor, targetID); wErr == nil {
				t.SendMsgToTgbot(chatId, text)
			} else {
				t.SendMsgToTgbot(chatId, "⛔ دسترسی مجاز نیست.")
			}
		} else {
			t.SendMsgToTgbot(chatId, "⛔ دسترسی مجاز نیست.")
		}
		return
	case "resellers":
		if actor, err := telegramManagerActor(database.GetDB(), chatId); err == nil && actor != nil {
			if text, rErr := FormatResellersCommandText(actor); rErr == nil {
				t.SendMsgToTgbot(chatId, text)
			} else {
				t.SendMsgToTgbot(chatId, "⛔ دسترسی مجاز نیست.")
			}
		} else {
			t.SendMsgToTgbot(chatId, "⛔ دسترسی مجاز نیست.")
		}
		return
	case "help":
		if !linkedTelegramCommandAllowed(database.GetDB(), chatId, telegramFeatureHelp) {
			return
		}
		onlyMessage = !linkedTelegramCommandAllowed(database.GetDB(), chatId, telegramFeatureMenu)
		msg += t.I18nBot("tgbot.commands.help")
		msg += t.I18nBot("tgbot.commands.pleaseChoose")
	case "start":
		if len(commandArgs) > 0 && strings.HasPrefix(commandArgs[0], telegramManagerPrefix) &&
			message.From != nil && !message.From.IsBot && message.Chat.Type == "private" && chatId == message.From.ID {
			text := "حساب مدیریت پنل به تلگرام متصل شد."
			if err := consumeTelegramManagerLink(database.GetDB(), commandArgs[0], chatId); err != nil {
				text = "اتصال انجام نشد. لینک نامعتبر است یا این حساب تلگرام قبلاً به حساب مدیر دیگری متصل شده است."
			}
			t.sendTelegramMessage(chatId, text, t.withMainMenu(nil))
			return
		}
		if len(commandArgs) > 0 && strings.HasPrefix(commandArgs[0], telegramLinkPrefix) &&
			message.From != nil && !message.From.IsBot && message.Chat.Type == "private" && chatId == message.From.ID {
			err := consumeTelegramLink(database.GetDB(), commandArgs[0], message.From.ID, message.From.Username, time.Now())
			switch {
			case err == nil:
				msg += t.I18nBot("tgbot.messages.connectionSucceeded") + "\n\n"
				websocket.BroadcastInvalidate(websocket.MessageTypeInbounds)
			case errors.Is(err, errTelegramLinkInvalid):
				msg += t.I18nBot("tgbot.messages.connectionInvalid") + "\n\n"
			default:
				msg += t.I18nBot("tgbot.answers.errorOperation") + "\n\n"
			}
		}
		msg += t.I18nBot("tgbot.commands.start", "Firstname=="+html.EscapeString(message.From.FirstName))
		if isAdmin {
			msg += t.I18nBot("tgbot.commands.welcome", "Hostname=="+hostname)
		}
		msg += "\n\n" + t.I18nBot("tgbot.commands.pleaseChoose")
	case "status":
		if !linkedTelegramCommandAllowed(database.GetDB(), chatId, telegramFeatureStatus) {
			return
		}
		onlyMessage = true
		msg += t.I18nBot("tgbot.commands.status")
	case "id":
		if !linkedTelegramCommandAllowed(database.GetDB(), chatId, telegramFeatureID) {
			return
		}
		onlyMessage = true
		msg += t.I18nBot("tgbot.commands.getID", "ID=="+strconv.FormatInt(message.From.ID, 10))
	case "usage":
		onlyMessage = true
		if len(commandArgs) > 0 {
			email := strings.Join(commandArgs, " ")
			if isAdmin {
				t.searchClient(chatId, email)
			} else {
				t.getClientUsage(chatId, message.From.ID, email)
			}
		} else {
			msg += t.I18nBot("tgbot.commands.usage")
		}
	case "inbound":
		onlyMessage = true
		if isAdmin && len(commandArgs) > 0 {
			t.searchInbound(chatId, commandArgs[0])
		} else {
			handleUnknownCommand()
		}
	case "restart":
		onlyMessage = true
		if isAdmin {
			if len(commandArgs) == 0 {
				if t.xrayService.IsXrayRunning() {
					err := t.xrayService.RestartXray(true)
					if err != nil {
						msg += t.I18nBot("tgbot.commands.restartFailed", "Error=="+err.Error())
					} else {
						msg += t.I18nBot("tgbot.commands.restartSuccess")
					}
				} else {
					msg += t.I18nBot("tgbot.commands.xrayNotRunning")
				}
			} else {
				handleUnknownCommand()
				msg += t.I18nBot("tgbot.commands.restartUsage")
			}
		} else {
			handleUnknownCommand()
		}
	default:
		handleUnknownCommand()
	}

	if msg != "" {
		t.sendResponse(chatId, msg, onlyMessage, isAdmin)
	}
}

// sendResponse sends the response message based on the onlyMessage flag.
func (t *Tgbot) sendResponse(chatId int64, msg string, onlyMessage, isAdmin bool) {
	if onlyMessage {
		t.SendMsgToTgbot(chatId, msg)
	} else {
		t.SendAnswer(chatId, msg, isAdmin)
	}
}

// randomLowerAndNum generates a random string of lowercase letters and numbers.
func (t *Tgbot) randomLowerAndNum(length int) string {
	charset := "abcdefghijklmnopqrstuvwxyz0123456789"
	bytes := make([]byte, length)
	for i := range bytes {
		randomIndex, _ := rand.Int(rand.Reader, big.NewInt(int64(len(charset))))
		bytes[i] = charset[randomIndex.Int64()]
	}
	return string(bytes)
}

// randomShadowSocksPassword generates a random password for Shadowsocks.
func (t *Tgbot) randomShadowSocksPassword() string {
	array := make([]byte, 32)
	_, err := rand.Read(array)
	if err != nil {
		return t.randomLowerAndNum(32)
	}
	return base64.StdEncoding.EncodeToString(array)
}

func isTelegramClientCallback(action string) bool {
	switch action {
	case "client_traffic", "client_sub_links", "client_individual_links", "client_qr_links":
		return true
	default:
		return false
	}
}

func (t *Tgbot) canAccessTelegramClient(telegramID int64, email string) bool {
	if telegramID <= 0 {
		return false
	}
	account, err := (&AccountService{}).GetAccountByEmail(email)
	if err != nil {
		return false
	}
	if account != nil {
		return account.TgID == telegramID
	}
	accounts, err := t.telegramReportAccounts()
	return err == nil && slices.ContainsFunc(accounts, func(account telegramReportAccount) bool {
		return accountKey(account.traffic.Email) == accountKey(email) && account.telegramID == telegramID
	})
}

// Keep spaces in an account name while reading numeric keypad arguments from the right.
func telegramNumericCallback(query string, maxArgs int) []string {
	action, rest, _ := strings.Cut(query, " ")
	if email, suffix, ok := strings.Cut(rest, "\t"); ok {
		return append([]string{action, email}, strings.Fields(suffix)...)
	}
	args := make([]string, 0, maxArgs+2)
	for len(args) < maxArgs {
		index := strings.LastIndexByte(rest, ' ')
		if index < 0 {
			break
		}
		if _, err := strconv.Atoi(rest[index+1:]); err != nil {
			break
		}
		args = append(args, rest[index+1:])
		rest = rest[:index]
	}
	slices.Reverse(args)
	return append([]string{action, rest}, args...)
}

// answerCallback processes callback queries from inline keyboards.
func (t *Tgbot) answerCallback(callbackQuery *telego.CallbackQuery, isAdmin bool) {
	chatId := callbackQuery.Message.GetChat().ID

	if decoded, err := t.decodeQuery(callbackQuery.Data); err == nil {
		if t.handleTelegramClientListCallback(callbackQuery, decoded, isAdmin) ||
			t.handleTelegramConnectionCallback(callbackQuery, decoded, isAdmin) {
			return
		}
	}

	if !isAdmin {
		decoded, err := t.decodeQuery(callbackQuery.Data)
		action, email, hasEmail := strings.Cut(decoded, " ")
		allowed := err == nil && isTelegramClientCallback(action)
		if allowed && hasEmail {
			allowed = (action == "client_sub_links" || action == "client_individual_links" || action == "client_qr_links") &&
				t.canAccessTelegramClient(callbackQuery.From.ID, email)
		}
		if !allowed {
			t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.noResult"))
			return
		}
		callbackQuery.Data = decoded
	}

	if isAdmin {
		if strings.HasPrefix(callbackQuery.Data, "wallet_topup_") {
			parts := strings.SplitN(callbackQuery.Data, ":", 2)
			if len(parts) == 2 {
				reqID, convErr := strconv.Atoi(parts[1])
				action := strings.TrimPrefix(parts[0], "wallet_topup_")
				actor, actorErr := telegramManagerActor(database.GetDB(), chatId)
				if convErr == nil && actorErr == nil {
					if req, err := HandleTopupApprovalAction(actor, reqID, action); err == nil {
						t.sendCallbackAnswerTgBot(callbackQuery.ID, fmt.Sprintf("Done: #%d -> %s", req.ID, req.State))
						t.SendMsgToTgbot(chatId, fmt.Sprintf("✅ درخواست شارژ #%d به وضعیت %s تغییر یافت.", req.ID, req.State))
						return
					}
				}
			}
			t.sendCallbackAnswerTgBot(callbackQuery.ID, "⛔ دسترسی مجاز نیست.")
			return
		}
		// get query from hash storage
		decodedQuery, err := t.decodeQuery(callbackQuery.Data)
		if err != nil {
			t.SendMsgToTgbot(chatId, t.I18nBot("tgbot.noQuery"))
			return
		}
		dataArray := strings.Split(decodedQuery, " ")
		switch dataArray[0] {
		case "client_sub_links", "client_individual_links", "client_qr_links", "client_get_usage",
			"client_refresh", "client_cancel", "ips_refresh", "ips_cancel", "tgid_refresh", "tgid_cancel",
			"reset_traffic", "reset_traffic_c", "limit_traffic", "reset_exp", "ip_limit", "clear_ips",
			"clear_ips_c", "ip_log", "tg_user", "tgid_remove", "tgid_remove_c", "toggle_enable",
			"toggle_enable_c", "client_groups":
			dataArray = strings.SplitN(decodedQuery, " ", 2)
		case "limit_traffic_c", "reset_exp_c", "ip_limit_c":
			dataArray = telegramNumericCallback(decodedQuery, 1)
		case "limit_traffic_in", "reset_exp_in", "ip_limit_in":
			dataArray = telegramNumericCallback(decodedQuery, 2)
		case "client_group_toggle":
			dataArray = strings.SplitN(decodedQuery, " ", 3)
		}

		if len(dataArray) >= 2 && len(dataArray[1]) > 0 {
			email := dataArray[1]
			switch dataArray[0] {
			case "onlines_page":
				page, err := strconv.Atoi(email)
				if err == nil {
					t.sendCallbackAnswerTgBot(callbackQuery.ID, "")
					t.onlineClients(chatId, page, callbackQuery.Message.GetMessageID())
				}
			case "get_clients_for_sub":
				t.telegramAccountList(chatId, "client_sub_links")
			case "get_clients_for_individual":
				t.telegramAccountList(chatId, "client_individual_links")
			case "get_clients_for_qr":
				t.telegramAccountList(chatId, "client_qr_links")
			case "client_sub_links":
				t.sendClientSubLinks(chatId, email)
				return
			case "client_individual_links":
				t.sendClientIndividualLinks(chatId, email)
				return
			case "client_qr_links":
				t.sendClientQRLinks(chatId, email)
				return
			case "client_get_usage":
				t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.messages.email", "Email=="+email))
				t.searchClient(chatId, email)
			case "client_refresh":
				t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.clientRefreshSuccess", "Email=="+email))
				t.searchClient(chatId, email, callbackQuery.Message.GetMessageID())
			case "client_cancel":
				t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.canceled", "Email=="+email))
				t.searchClient(chatId, email, callbackQuery.Message.GetMessageID())
			case "ips_refresh":
				t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.IpRefreshSuccess", "Email=="+email))
				t.searchClientIps(chatId, email, callbackQuery.Message.GetMessageID())
			case "ips_cancel":
				t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.canceled", "Email=="+email))
				t.searchClientIps(chatId, email, callbackQuery.Message.GetMessageID())
			case "tgid_refresh":
				t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.TGIdRefreshSuccess", "Email=="+email))
				t.clientTelegramUserInfo(chatId, email, callbackQuery.Message.GetMessageID())
			case "tgid_cancel":
				t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.canceled", "Email=="+email))
				t.clientTelegramUserInfo(chatId, email, callbackQuery.Message.GetMessageID())
			case "reset_traffic":
				inlineKeyboard := tu.InlineKeyboard(
					tu.InlineKeyboardRow(
						tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.cancelReset")).WithCallbackData(t.encodeQuery("client_cancel "+email)),
					),
					tu.InlineKeyboardRow(
						tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.confirmResetTraffic")).WithCallbackData(t.encodeQuery("reset_traffic_c "+email)),
					),
				)
				t.editMessageCallbackTgBot(chatId, callbackQuery.Message.GetMessageID(), inlineKeyboard)
			case "reset_traffic_c":
				err := t.inboundService.ResetClientTrafficByEmail(email)
				if err == nil {
					t.notifyPanelClientChange(false)
					t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.resetTrafficSuccess", "Email=="+email))
					t.searchClient(chatId, email, callbackQuery.Message.GetMessageID())
				} else {
					t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.errorOperation"))
				}
			case "limit_traffic":
				inlineKeyboard := tu.InlineKeyboard(
					tu.InlineKeyboardRow(
						tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.cancel")).WithCallbackData(t.encodeQuery("client_cancel "+email)),
					),
					tu.InlineKeyboardRow(
						tu.InlineKeyboardButton(t.I18nBot("tgbot.unlimited")).WithCallbackData(t.encodeQuery("limit_traffic_c "+email+"\t0")),
						tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.custom")).WithCallbackData(t.encodeQuery("limit_traffic_in "+email+"\t0")),
					),
					tu.InlineKeyboardRow(
						tu.InlineKeyboardButton("1 GB").WithCallbackData(t.encodeQuery("limit_traffic_c "+email+"\t1")),
						tu.InlineKeyboardButton("5 GB").WithCallbackData(t.encodeQuery("limit_traffic_c "+email+"\t5")),
						tu.InlineKeyboardButton("10 GB").WithCallbackData(t.encodeQuery("limit_traffic_c "+email+"\t10")),
					),
					tu.InlineKeyboardRow(
						tu.InlineKeyboardButton("20 GB").WithCallbackData(t.encodeQuery("limit_traffic_c "+email+"\t20")),
						tu.InlineKeyboardButton("30 GB").WithCallbackData(t.encodeQuery("limit_traffic_c "+email+"\t30")),
						tu.InlineKeyboardButton("40 GB").WithCallbackData(t.encodeQuery("limit_traffic_c "+email+"\t40")),
					),
					tu.InlineKeyboardRow(
						tu.InlineKeyboardButton("50 GB").WithCallbackData(t.encodeQuery("limit_traffic_c "+email+"\t50")),
						tu.InlineKeyboardButton("60 GB").WithCallbackData(t.encodeQuery("limit_traffic_c "+email+"\t60")),
						tu.InlineKeyboardButton("80 GB").WithCallbackData(t.encodeQuery("limit_traffic_c "+email+"\t80")),
					),
					tu.InlineKeyboardRow(
						tu.InlineKeyboardButton("100 GB").WithCallbackData(t.encodeQuery("limit_traffic_c "+email+"\t100")),
						tu.InlineKeyboardButton("150 GB").WithCallbackData(t.encodeQuery("limit_traffic_c "+email+"\t150")),
						tu.InlineKeyboardButton("200 GB").WithCallbackData(t.encodeQuery("limit_traffic_c "+email+"\t200")),
					),
				)
				t.editMessageCallbackTgBot(chatId, callbackQuery.Message.GetMessageID(), inlineKeyboard)
			case "limit_traffic_c":
				if len(dataArray) == 3 {
					limitTraffic, err := strconv.Atoi(dataArray[2])
					if err == nil {
						needRestart, err := t.editTelegramAccount(email, func(a *model.Account) error {
							a.TotalGB = int64(limitTraffic) * 1024 * 1024 * 1024
							return nil
						}, func() (bool, error) { return t.inboundService.ResetClientTrafficLimitByEmail(email, limitTraffic) })
						if err == nil {
							t.notifyPanelClientChange(needRestart)
							t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.setTrafficLimitSuccess", "Email=="+email))
							t.searchClient(chatId, email, callbackQuery.Message.GetMessageID())
							return
						}
					}
				}
				t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.errorOperation"))
				t.searchClient(chatId, email, callbackQuery.Message.GetMessageID())
			case "limit_traffic_in":
				if len(dataArray) >= 3 {
					oldInputNumber, err := strconv.Atoi(dataArray[2])
					inputNumber := oldInputNumber
					if err == nil {
						if len(dataArray) == 4 {
							num, err := strconv.Atoi(dataArray[3])
							if err == nil {
								switch num {
								case -2:
									inputNumber = 0
								case -1:
									if inputNumber > 0 {
										inputNumber = (inputNumber / 10)
									}
								default:
									inputNumber = (inputNumber * 10) + num
								}
							}
							if inputNumber == oldInputNumber {
								t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.successfulOperation"))
								return
							}
							if inputNumber >= 999999 {
								t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.errorOperation"))
								return
							}
						}
						inlineKeyboard := tu.InlineKeyboard(
							tu.InlineKeyboardRow(
								tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.cancel")).WithCallbackData(t.encodeQuery("client_cancel "+email)),
							),
							tu.InlineKeyboardRow(
								tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.confirmNumberAdd", "Num=="+strconv.Itoa(inputNumber))).WithCallbackData(t.encodeQuery("limit_traffic_c "+email+"\t"+strconv.Itoa(inputNumber))),
							),
							tu.InlineKeyboardRow(
								tu.InlineKeyboardButton("1").WithCallbackData(t.encodeQuery("limit_traffic_in "+email+"\t"+strconv.Itoa(inputNumber)+" 1")),
								tu.InlineKeyboardButton("2").WithCallbackData(t.encodeQuery("limit_traffic_in "+email+"\t"+strconv.Itoa(inputNumber)+" 2")),
								tu.InlineKeyboardButton("3").WithCallbackData(t.encodeQuery("limit_traffic_in "+email+"\t"+strconv.Itoa(inputNumber)+" 3")),
							),
							tu.InlineKeyboardRow(
								tu.InlineKeyboardButton("4").WithCallbackData(t.encodeQuery("limit_traffic_in "+email+"\t"+strconv.Itoa(inputNumber)+" 4")),
								tu.InlineKeyboardButton("5").WithCallbackData(t.encodeQuery("limit_traffic_in "+email+"\t"+strconv.Itoa(inputNumber)+" 5")),
								tu.InlineKeyboardButton("6").WithCallbackData(t.encodeQuery("limit_traffic_in "+email+"\t"+strconv.Itoa(inputNumber)+" 6")),
							),
							tu.InlineKeyboardRow(
								tu.InlineKeyboardButton("7").WithCallbackData(t.encodeQuery("limit_traffic_in "+email+"\t"+strconv.Itoa(inputNumber)+" 7")),
								tu.InlineKeyboardButton("8").WithCallbackData(t.encodeQuery("limit_traffic_in "+email+"\t"+strconv.Itoa(inputNumber)+" 8")),
								tu.InlineKeyboardButton("9").WithCallbackData(t.encodeQuery("limit_traffic_in "+email+"\t"+strconv.Itoa(inputNumber)+" 9")),
							),
							tu.InlineKeyboardRow(
								tu.InlineKeyboardButton("🔄").WithCallbackData(t.encodeQuery("limit_traffic_in "+email+"\t"+strconv.Itoa(inputNumber)+" -2")),
								tu.InlineKeyboardButton("0").WithCallbackData(t.encodeQuery("limit_traffic_in "+email+"\t"+strconv.Itoa(inputNumber)+" 0")),
								tu.InlineKeyboardButton("⬅️").WithCallbackData(t.encodeQuery("limit_traffic_in "+email+"\t"+strconv.Itoa(inputNumber)+" -1")),
							),
						)
						t.editMessageCallbackTgBot(chatId, callbackQuery.Message.GetMessageID(), inlineKeyboard)
						return
					}
				}
				t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.errorOperation"))
				t.searchClient(chatId, email, callbackQuery.Message.GetMessageID())
			case "add_client_limit_traffic_c":
				limitTraffic, _ := strconv.ParseInt(dataArray[1], 10, 64)
				t.draft.TotalGB = limitTraffic * 1024 * 1024 * 1024
				messageId := callbackQuery.Message.GetMessageID()
				inbound, err := t.draftInbound()
				if err != nil {
					t.sendCallbackAnswerTgBot(callbackQuery.ID, err.Error())
					return
				}
				message_text, err := t.BuildInboundClientDataMessage(inbound.Remark, inbound.Protocol)
				if err != nil {
					t.sendCallbackAnswerTgBot(callbackQuery.ID, err.Error())
					return
				}

				t.addClient(callbackQuery.Message.GetChat().ID, message_text, messageId)
				t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.successfulOperation"))
			case "add_client_limit_traffic_in":
				if len(dataArray) >= 2 {
					oldInputNumber, err := strconv.Atoi(dataArray[1])
					inputNumber := oldInputNumber
					if err == nil {
						if len(dataArray) == 3 {
							num, err := strconv.Atoi(dataArray[2])
							if err == nil {
								switch num {
								case -2:
									inputNumber = 0
								case -1:
									if inputNumber > 0 {
										inputNumber = (inputNumber / 10)
									}
								default:
									inputNumber = (inputNumber * 10) + num
								}
							}
							if inputNumber == oldInputNumber {
								t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.successfulOperation"))
								return
							}
							if inputNumber >= 999999 {
								t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.errorOperation"))
								return
							}
						}
						inlineKeyboard := tu.InlineKeyboard(
							tu.InlineKeyboardRow(
								tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.cancel")).WithCallbackData(t.encodeQuery("add_client_default_traffic_exp")),
							),
							tu.InlineKeyboardRow(
								tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.confirmNumberAdd", "Num=="+strconv.Itoa(inputNumber))).WithCallbackData(t.encodeQuery("add_client_limit_traffic_c "+strconv.Itoa(inputNumber))),
							),
							tu.InlineKeyboardRow(
								tu.InlineKeyboardButton("1").WithCallbackData(t.encodeQuery("add_client_limit_traffic_in "+strconv.Itoa(inputNumber)+" 1")),
								tu.InlineKeyboardButton("2").WithCallbackData(t.encodeQuery("add_client_limit_traffic_in "+strconv.Itoa(inputNumber)+" 2")),
								tu.InlineKeyboardButton("3").WithCallbackData(t.encodeQuery("add_client_limit_traffic_in "+strconv.Itoa(inputNumber)+" 3")),
							),
							tu.InlineKeyboardRow(
								tu.InlineKeyboardButton("4").WithCallbackData(t.encodeQuery("add_client_limit_traffic_in "+strconv.Itoa(inputNumber)+" 4")),
								tu.InlineKeyboardButton("5").WithCallbackData(t.encodeQuery("add_client_limit_traffic_in "+strconv.Itoa(inputNumber)+" 5")),
								tu.InlineKeyboardButton("6").WithCallbackData(t.encodeQuery("add_client_limit_traffic_in "+strconv.Itoa(inputNumber)+" 6")),
							),
							tu.InlineKeyboardRow(
								tu.InlineKeyboardButton("7").WithCallbackData(t.encodeQuery("add_client_limit_traffic_in "+strconv.Itoa(inputNumber)+" 7")),
								tu.InlineKeyboardButton("8").WithCallbackData(t.encodeQuery("add_client_limit_traffic_in "+strconv.Itoa(inputNumber)+" 8")),
								tu.InlineKeyboardButton("9").WithCallbackData(t.encodeQuery("add_client_limit_traffic_in "+strconv.Itoa(inputNumber)+" 9")),
							),
							tu.InlineKeyboardRow(
								tu.InlineKeyboardButton("🔄").WithCallbackData(t.encodeQuery("add_client_limit_traffic_in "+strconv.Itoa(inputNumber)+" -2")),
								tu.InlineKeyboardButton("0").WithCallbackData(t.encodeQuery("add_client_limit_traffic_in "+strconv.Itoa(inputNumber)+" 0")),
								tu.InlineKeyboardButton("⬅️").WithCallbackData(t.encodeQuery("add_client_limit_traffic_in "+strconv.Itoa(inputNumber)+" -1")),
							),
						)
						t.editMessageCallbackTgBot(chatId, callbackQuery.Message.GetMessageID(), inlineKeyboard)
						return
					}
				}
			case "reset_exp":
				inlineKeyboard := tu.InlineKeyboard(
					tu.InlineKeyboardRow(
						tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.cancelReset")).WithCallbackData(t.encodeQuery("client_cancel "+email)),
					),
					tu.InlineKeyboardRow(
						tu.InlineKeyboardButton(t.I18nBot("tgbot.unlimited")).WithCallbackData(t.encodeQuery("reset_exp_c "+email+"\t0")),
						tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.custom")).WithCallbackData(t.encodeQuery("reset_exp_in "+email+"\t0")),
					),
					tu.InlineKeyboardRow(
						tu.InlineKeyboardButton(t.I18nBot("tgbot.add")+" 7 "+t.I18nBot("tgbot.days")).WithCallbackData(t.encodeQuery("reset_exp_c "+email+"\t7")),
						tu.InlineKeyboardButton(t.I18nBot("tgbot.add")+" 10 "+t.I18nBot("tgbot.days")).WithCallbackData(t.encodeQuery("reset_exp_c "+email+"\t10")),
					),
					tu.InlineKeyboardRow(
						tu.InlineKeyboardButton(t.I18nBot("tgbot.add")+" 14 "+t.I18nBot("tgbot.days")).WithCallbackData(t.encodeQuery("reset_exp_c "+email+"\t14")),
						tu.InlineKeyboardButton(t.I18nBot("tgbot.add")+" 20 "+t.I18nBot("tgbot.days")).WithCallbackData(t.encodeQuery("reset_exp_c "+email+"\t20")),
					),
					tu.InlineKeyboardRow(
						tu.InlineKeyboardButton(t.I18nBot("tgbot.add")+" 1 "+t.I18nBot("tgbot.month")).WithCallbackData(t.encodeQuery("reset_exp_c "+email+"\t30")),
						tu.InlineKeyboardButton(t.I18nBot("tgbot.add")+" 3 "+t.I18nBot("tgbot.months")).WithCallbackData(t.encodeQuery("reset_exp_c "+email+"\t90")),
					),
					tu.InlineKeyboardRow(
						tu.InlineKeyboardButton(t.I18nBot("tgbot.add")+" 6 "+t.I18nBot("tgbot.months")).WithCallbackData(t.encodeQuery("reset_exp_c "+email+"\t180")),
						tu.InlineKeyboardButton(t.I18nBot("tgbot.add")+" 12 "+t.I18nBot("tgbot.months")).WithCallbackData(t.encodeQuery("reset_exp_c "+email+"\t365")),
					),
				)
				t.editMessageCallbackTgBot(chatId, callbackQuery.Message.GetMessageID(), inlineKeyboard)
			case "reset_exp_c":
				if len(dataArray) == 3 {
					days, err := strconv.ParseInt(dataArray[2], 10, 64)
					if err == nil {
						var date int64
						if days > 0 {
							traffic, err := t.telegramAccountTraffic(email)
							if err != nil {
								logger.Warning(err)
								msg := t.I18nBot("tgbot.wentWrong")
								t.SendMsgToTgbot(chatId, msg)
								return
							}
							if traffic == nil {
								msg := t.I18nBot("tgbot.noResult")
								t.SendMsgToTgbot(chatId, msg)
								return
							}

							if traffic.ExpiryTime > 0 {
								if traffic.ExpiryTime-time.Now().Unix()*1000 < 0 {
									date = -int64(days * 24 * 60 * 60000)
								} else {
									date = traffic.ExpiryTime + int64(days*24*60*60000)
								}
							} else {
								date = traffic.ExpiryTime - int64(days*24*60*60000)
							}

						}
						needRestart, err := t.editTelegramAccount(email, func(a *model.Account) error {
							a.ExpiryTime = date
							return nil
						}, func() (bool, error) { return t.inboundService.ResetClientExpiryTimeByEmail(email, date) })
						if err == nil {
							t.notifyPanelClientChange(needRestart)
							t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.expireResetSuccess", "Email=="+email))
							t.searchClient(chatId, email, callbackQuery.Message.GetMessageID())
							return
						}
					}
				}
				t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.errorOperation"))
				t.searchClient(chatId, email, callbackQuery.Message.GetMessageID())
			case "reset_exp_in":
				if len(dataArray) >= 3 {
					oldInputNumber, err := strconv.Atoi(dataArray[2])
					inputNumber := oldInputNumber
					if err == nil {
						if len(dataArray) == 4 {
							num, err := strconv.Atoi(dataArray[3])
							if err == nil {
								switch num {
								case -2:
									inputNumber = 0
								case -1:
									if inputNumber > 0 {
										inputNumber = (inputNumber / 10)
									}
								default:
									inputNumber = (inputNumber * 10) + num
								}
							}
							if inputNumber == oldInputNumber {
								t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.successfulOperation"))
								return
							}
							if inputNumber >= 999999 {
								t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.errorOperation"))
								return
							}
						}
						inlineKeyboard := tu.InlineKeyboard(
							tu.InlineKeyboardRow(
								tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.cancel")).WithCallbackData(t.encodeQuery("client_cancel "+email)),
							),
							tu.InlineKeyboardRow(
								tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.confirmNumber", "Num=="+strconv.Itoa(inputNumber))).WithCallbackData(t.encodeQuery("reset_exp_c "+email+"\t"+strconv.Itoa(inputNumber))),
							),
							tu.InlineKeyboardRow(
								tu.InlineKeyboardButton("1").WithCallbackData(t.encodeQuery("reset_exp_in "+email+"\t"+strconv.Itoa(inputNumber)+" 1")),
								tu.InlineKeyboardButton("2").WithCallbackData(t.encodeQuery("reset_exp_in "+email+"\t"+strconv.Itoa(inputNumber)+" 2")),
								tu.InlineKeyboardButton("3").WithCallbackData(t.encodeQuery("reset_exp_in "+email+"\t"+strconv.Itoa(inputNumber)+" 3")),
							),
							tu.InlineKeyboardRow(
								tu.InlineKeyboardButton("4").WithCallbackData(t.encodeQuery("reset_exp_in "+email+"\t"+strconv.Itoa(inputNumber)+" 4")),
								tu.InlineKeyboardButton("5").WithCallbackData(t.encodeQuery("reset_exp_in "+email+"\t"+strconv.Itoa(inputNumber)+" 5")),
								tu.InlineKeyboardButton("6").WithCallbackData(t.encodeQuery("reset_exp_in "+email+"\t"+strconv.Itoa(inputNumber)+" 6")),
							),
							tu.InlineKeyboardRow(
								tu.InlineKeyboardButton("7").WithCallbackData(t.encodeQuery("reset_exp_in "+email+"\t"+strconv.Itoa(inputNumber)+" 7")),
								tu.InlineKeyboardButton("8").WithCallbackData(t.encodeQuery("reset_exp_in "+email+"\t"+strconv.Itoa(inputNumber)+" 8")),
								tu.InlineKeyboardButton("9").WithCallbackData(t.encodeQuery("reset_exp_in "+email+"\t"+strconv.Itoa(inputNumber)+" 9")),
							),
							tu.InlineKeyboardRow(
								tu.InlineKeyboardButton("🔄").WithCallbackData(t.encodeQuery("reset_exp_in "+email+"\t"+strconv.Itoa(inputNumber)+" -2")),
								tu.InlineKeyboardButton("0").WithCallbackData(t.encodeQuery("reset_exp_in "+email+"\t"+strconv.Itoa(inputNumber)+" 0")),
								tu.InlineKeyboardButton("⬅️").WithCallbackData(t.encodeQuery("reset_exp_in "+email+"\t"+strconv.Itoa(inputNumber)+" -1")),
							),
						)
						t.editMessageCallbackTgBot(chatId, callbackQuery.Message.GetMessageID(), inlineKeyboard)
						return
					}
				}
				t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.errorOperation"))
				t.searchClient(chatId, email, callbackQuery.Message.GetMessageID())
			case "add_client_reset_exp_c":
				t.draft.ExpiryTime = 0
				days, _ := strconv.ParseInt(dataArray[1], 10, 64)
				var date int64
				if t.draft.ExpiryTime > 0 {
					if t.draft.ExpiryTime-time.Now().Unix()*1000 < 0 {
						date = -int64(days * 24 * 60 * 60000)
					} else {
						date = t.draft.ExpiryTime + int64(days*24*60*60000)
					}
				} else {
					date = t.draft.ExpiryTime - int64(days*24*60*60000)
				}
				t.draft.ExpiryTime = date

				messageId := callbackQuery.Message.GetMessageID()
				inbound, err := t.draftInbound()
				if err != nil {
					t.sendCallbackAnswerTgBot(callbackQuery.ID, err.Error())
					return
				}
				message_text, err := t.BuildInboundClientDataMessage(inbound.Remark, inbound.Protocol)
				if err != nil {
					t.sendCallbackAnswerTgBot(callbackQuery.ID, err.Error())
					return
				}

				t.addClient(callbackQuery.Message.GetChat().ID, message_text, messageId)
				t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.successfulOperation"))
			case "add_client_reset_exp_in":
				if len(dataArray) >= 2 {
					oldInputNumber, err := strconv.Atoi(dataArray[1])
					inputNumber := oldInputNumber
					if err == nil {
						if len(dataArray) == 3 {
							num, err := strconv.Atoi(dataArray[2])
							if err == nil {
								switch num {
								case -2:
									inputNumber = 0
								case -1:
									if inputNumber > 0 {
										inputNumber = (inputNumber / 10)
									}
								default:
									inputNumber = (inputNumber * 10) + num
								}
							}
							if inputNumber == oldInputNumber {
								t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.successfulOperation"))
								return
							}
							if inputNumber >= 999999 {
								t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.errorOperation"))
								return
							}
						}
						inlineKeyboard := tu.InlineKeyboard(
							tu.InlineKeyboardRow(
								tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.cancel")).WithCallbackData(t.encodeQuery("add_client_default_traffic_exp")),
							),
							tu.InlineKeyboardRow(
								tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.confirmNumberAdd", "Num=="+strconv.Itoa(inputNumber))).WithCallbackData(t.encodeQuery("add_client_reset_exp_c "+strconv.Itoa(inputNumber))),
							),
							tu.InlineKeyboardRow(
								tu.InlineKeyboardButton("1").WithCallbackData(t.encodeQuery("add_client_reset_exp_in "+strconv.Itoa(inputNumber)+" 1")),
								tu.InlineKeyboardButton("2").WithCallbackData(t.encodeQuery("add_client_reset_exp_in "+strconv.Itoa(inputNumber)+" 2")),
								tu.InlineKeyboardButton("3").WithCallbackData(t.encodeQuery("add_client_reset_exp_in "+strconv.Itoa(inputNumber)+" 3")),
							),
							tu.InlineKeyboardRow(
								tu.InlineKeyboardButton("4").WithCallbackData(t.encodeQuery("add_client_reset_exp_in "+strconv.Itoa(inputNumber)+" 4")),
								tu.InlineKeyboardButton("5").WithCallbackData(t.encodeQuery("add_client_reset_exp_in "+strconv.Itoa(inputNumber)+" 5")),
								tu.InlineKeyboardButton("6").WithCallbackData(t.encodeQuery("add_client_reset_exp_in "+strconv.Itoa(inputNumber)+" 6")),
							),
							tu.InlineKeyboardRow(
								tu.InlineKeyboardButton("7").WithCallbackData(t.encodeQuery("add_client_reset_exp_in "+strconv.Itoa(inputNumber)+" 7")),
								tu.InlineKeyboardButton("8").WithCallbackData(t.encodeQuery("add_client_reset_exp_in "+strconv.Itoa(inputNumber)+" 8")),
								tu.InlineKeyboardButton("9").WithCallbackData(t.encodeQuery("add_client_reset_exp_in "+strconv.Itoa(inputNumber)+" 9")),
							),
							tu.InlineKeyboardRow(
								tu.InlineKeyboardButton("🔄").WithCallbackData(t.encodeQuery("add_client_reset_exp_in "+strconv.Itoa(inputNumber)+" -2")),
								tu.InlineKeyboardButton("0").WithCallbackData(t.encodeQuery("add_client_reset_exp_in "+strconv.Itoa(inputNumber)+" 0")),
								tu.InlineKeyboardButton("⬅️").WithCallbackData(t.encodeQuery("add_client_reset_exp_in "+strconv.Itoa(inputNumber)+" -1")),
							),
						)
						t.editMessageCallbackTgBot(chatId, callbackQuery.Message.GetMessageID(), inlineKeyboard)
						return
					}
				}
			case "ip_limit":
				inlineKeyboard := tu.InlineKeyboard(
					tu.InlineKeyboardRow(
						tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.cancelIpLimit")).WithCallbackData(t.encodeQuery("client_cancel "+email)),
					),
					tu.InlineKeyboardRow(
						tu.InlineKeyboardButton(t.I18nBot("tgbot.unlimited")).WithCallbackData(t.encodeQuery("ip_limit_c "+email+"\t0")),
						tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.custom")).WithCallbackData(t.encodeQuery("ip_limit_in "+email+"\t0")),
					),
					tu.InlineKeyboardRow(
						tu.InlineKeyboardButton("1").WithCallbackData(t.encodeQuery("ip_limit_c "+email+"\t1")),
						tu.InlineKeyboardButton("2").WithCallbackData(t.encodeQuery("ip_limit_c "+email+"\t2")),
					),
					tu.InlineKeyboardRow(
						tu.InlineKeyboardButton("3").WithCallbackData(t.encodeQuery("ip_limit_c "+email+"\t3")),
						tu.InlineKeyboardButton("4").WithCallbackData(t.encodeQuery("ip_limit_c "+email+"\t4")),
					),
					tu.InlineKeyboardRow(
						tu.InlineKeyboardButton("5").WithCallbackData(t.encodeQuery("ip_limit_c "+email+"\t5")),
						tu.InlineKeyboardButton("6").WithCallbackData(t.encodeQuery("ip_limit_c "+email+"\t6")),
						tu.InlineKeyboardButton("7").WithCallbackData(t.encodeQuery("ip_limit_c "+email+"\t7")),
					),
					tu.InlineKeyboardRow(
						tu.InlineKeyboardButton("8").WithCallbackData(t.encodeQuery("ip_limit_c "+email+"\t8")),
						tu.InlineKeyboardButton("9").WithCallbackData(t.encodeQuery("ip_limit_c "+email+"\t9")),
						tu.InlineKeyboardButton("10").WithCallbackData(t.encodeQuery("ip_limit_c "+email+"\t10")),
					),
				)
				t.editMessageCallbackTgBot(chatId, callbackQuery.Message.GetMessageID(), inlineKeyboard)
			case "ip_limit_c":
				if len(dataArray) == 3 {
					count, err := strconv.Atoi(dataArray[2])
					if err == nil {
						needRestart, err := t.editTelegramAccount(email, func(a *model.Account) error {
							a.LimitIP = count
							return nil
						}, func() (bool, error) { return t.inboundService.ResetClientIpLimitByEmail(email, count) })
						if err == nil {
							t.notifyPanelClientChange(needRestart)
							t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.resetIpSuccess", "Email=="+email, "Count=="+strconv.Itoa(count)))
							t.searchClient(chatId, email, callbackQuery.Message.GetMessageID())
							return
						}
					}
				}
				t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.errorOperation"))
				t.searchClient(chatId, email, callbackQuery.Message.GetMessageID())
			case "ip_limit_in":
				if len(dataArray) >= 3 {
					oldInputNumber, err := strconv.Atoi(dataArray[2])
					inputNumber := oldInputNumber
					if err == nil {
						if len(dataArray) == 4 {
							num, err := strconv.Atoi(dataArray[3])
							if err == nil {
								switch num {
								case -2:
									inputNumber = 0
								case -1:
									if inputNumber > 0 {
										inputNumber = (inputNumber / 10)
									}
								default:
									inputNumber = (inputNumber * 10) + num
								}
							}
							if inputNumber == oldInputNumber {
								t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.successfulOperation"))
								return
							}
							if inputNumber >= 999999 {
								t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.errorOperation"))
								return
							}
						}
						inlineKeyboard := tu.InlineKeyboard(
							tu.InlineKeyboardRow(
								tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.cancel")).WithCallbackData(t.encodeQuery("client_cancel "+email)),
							),
							tu.InlineKeyboardRow(
								tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.confirmNumber", "Num=="+strconv.Itoa(inputNumber))).WithCallbackData(t.encodeQuery("ip_limit_c "+email+"\t"+strconv.Itoa(inputNumber))),
							),
							tu.InlineKeyboardRow(
								tu.InlineKeyboardButton("1").WithCallbackData(t.encodeQuery("ip_limit_in "+email+"\t"+strconv.Itoa(inputNumber)+" 1")),
								tu.InlineKeyboardButton("2").WithCallbackData(t.encodeQuery("ip_limit_in "+email+"\t"+strconv.Itoa(inputNumber)+" 2")),
								tu.InlineKeyboardButton("3").WithCallbackData(t.encodeQuery("ip_limit_in "+email+"\t"+strconv.Itoa(inputNumber)+" 3")),
							),
							tu.InlineKeyboardRow(
								tu.InlineKeyboardButton("4").WithCallbackData(t.encodeQuery("ip_limit_in "+email+"\t"+strconv.Itoa(inputNumber)+" 4")),
								tu.InlineKeyboardButton("5").WithCallbackData(t.encodeQuery("ip_limit_in "+email+"\t"+strconv.Itoa(inputNumber)+" 5")),
								tu.InlineKeyboardButton("6").WithCallbackData(t.encodeQuery("ip_limit_in "+email+"\t"+strconv.Itoa(inputNumber)+" 6")),
							),
							tu.InlineKeyboardRow(
								tu.InlineKeyboardButton("7").WithCallbackData(t.encodeQuery("ip_limit_in "+email+"\t"+strconv.Itoa(inputNumber)+" 7")),
								tu.InlineKeyboardButton("8").WithCallbackData(t.encodeQuery("ip_limit_in "+email+"\t"+strconv.Itoa(inputNumber)+" 8")),
								tu.InlineKeyboardButton("9").WithCallbackData(t.encodeQuery("ip_limit_in "+email+"\t"+strconv.Itoa(inputNumber)+" 9")),
							),
							tu.InlineKeyboardRow(
								tu.InlineKeyboardButton("🔄").WithCallbackData(t.encodeQuery("ip_limit_in "+email+"\t"+strconv.Itoa(inputNumber)+" -2")),
								tu.InlineKeyboardButton("0").WithCallbackData(t.encodeQuery("ip_limit_in "+email+"\t"+strconv.Itoa(inputNumber)+" 0")),
								tu.InlineKeyboardButton("⬅️").WithCallbackData(t.encodeQuery("ip_limit_in "+email+"\t"+strconv.Itoa(inputNumber)+" -1")),
							),
						)
						t.editMessageCallbackTgBot(chatId, callbackQuery.Message.GetMessageID(), inlineKeyboard)
						return
					}
				}
				t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.errorOperation"))
				t.searchClient(chatId, email, callbackQuery.Message.GetMessageID())
			case "add_client_ip_limit_c":
				if len(dataArray) == 2 {
					count, _ := strconv.Atoi(dataArray[1])
					t.draft.LimitIP = count
				}

				messageId := callbackQuery.Message.GetMessageID()
				inbound, err := t.draftInbound()
				if err != nil {
					t.sendCallbackAnswerTgBot(callbackQuery.ID, err.Error())
					return
				}
				message_text, err := t.BuildInboundClientDataMessage(inbound.Remark, inbound.Protocol)
				if err != nil {
					t.sendCallbackAnswerTgBot(callbackQuery.ID, err.Error())
					return
				}

				t.addClient(callbackQuery.Message.GetChat().ID, message_text, messageId)
				t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.successfulOperation"))
			case "add_client_ip_limit_in":
				if len(dataArray) >= 2 {
					oldInputNumber, err := strconv.Atoi(dataArray[1])
					inputNumber := oldInputNumber
					if err == nil {
						if len(dataArray) == 3 {
							num, err := strconv.Atoi(dataArray[2])
							if err == nil {
								switch num {
								case -2:
									inputNumber = 0
								case -1:
									if inputNumber > 0 {
										inputNumber = (inputNumber / 10)
									}
								default:
									inputNumber = (inputNumber * 10) + num
								}
							}
							if inputNumber == oldInputNumber {
								t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.successfulOperation"))
								return
							}
							if inputNumber >= 999999 {
								t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.errorOperation"))
								return
							}
						}
						inlineKeyboard := tu.InlineKeyboard(
							tu.InlineKeyboardRow(
								tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.cancel")).WithCallbackData(t.encodeQuery("add_client_default_ip_limit")),
							),
							tu.InlineKeyboardRow(
								tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.confirmNumber", "Num=="+strconv.Itoa(inputNumber))).WithCallbackData(t.encodeQuery("add_client_ip_limit_c "+strconv.Itoa(inputNumber))),
							),
							tu.InlineKeyboardRow(
								tu.InlineKeyboardButton("1").WithCallbackData(t.encodeQuery("add_client_ip_limit_in "+strconv.Itoa(inputNumber)+" 1")),
								tu.InlineKeyboardButton("2").WithCallbackData(t.encodeQuery("add_client_ip_limit_in "+strconv.Itoa(inputNumber)+" 2")),
								tu.InlineKeyboardButton("3").WithCallbackData(t.encodeQuery("add_client_ip_limit_in "+strconv.Itoa(inputNumber)+" 3")),
							),
							tu.InlineKeyboardRow(
								tu.InlineKeyboardButton("4").WithCallbackData(t.encodeQuery("add_client_ip_limit_in "+strconv.Itoa(inputNumber)+" 4")),
								tu.InlineKeyboardButton("5").WithCallbackData(t.encodeQuery("add_client_ip_limit_in "+strconv.Itoa(inputNumber)+" 5")),
								tu.InlineKeyboardButton("6").WithCallbackData(t.encodeQuery("add_client_ip_limit_in "+strconv.Itoa(inputNumber)+" 6")),
							),
							tu.InlineKeyboardRow(
								tu.InlineKeyboardButton("7").WithCallbackData(t.encodeQuery("add_client_ip_limit_in "+strconv.Itoa(inputNumber)+" 7")),
								tu.InlineKeyboardButton("8").WithCallbackData(t.encodeQuery("add_client_ip_limit_in "+strconv.Itoa(inputNumber)+" 8")),
								tu.InlineKeyboardButton("9").WithCallbackData(t.encodeQuery("add_client_ip_limit_in "+strconv.Itoa(inputNumber)+" 9")),
							),
							tu.InlineKeyboardRow(
								tu.InlineKeyboardButton("🔄").WithCallbackData(t.encodeQuery("add_client_ip_limit_in "+strconv.Itoa(inputNumber)+" -2")),
								tu.InlineKeyboardButton("0").WithCallbackData(t.encodeQuery("add_client_ip_limit_in "+strconv.Itoa(inputNumber)+" 0")),
								tu.InlineKeyboardButton("⬅️").WithCallbackData(t.encodeQuery("add_client_ip_limit_in "+strconv.Itoa(inputNumber)+" -1")),
							),
						)
						t.editMessageCallbackTgBot(chatId, callbackQuery.Message.GetMessageID(), inlineKeyboard)
						return
					}
				}
			case "clear_ips":
				inlineKeyboard := tu.InlineKeyboard(
					tu.InlineKeyboardRow(
						tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.cancel")).WithCallbackData(t.encodeQuery("ips_cancel "+email)),
					),
					tu.InlineKeyboardRow(
						tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.confirmClearIps")).WithCallbackData(t.encodeQuery("clear_ips_c "+email)),
					),
				)
				t.editMessageCallbackTgBot(chatId, callbackQuery.Message.GetMessageID(), inlineKeyboard)
			case "clear_ips_c":
				err := t.inboundService.ClearClientIps(email)
				if err == nil {
					t.notifyPanelClientChange(false)
					t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.clearIpSuccess", "Email=="+email))
					t.searchClientIps(chatId, email, callbackQuery.Message.GetMessageID())
				} else {
					t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.errorOperation"))
				}
			case "ip_log":
				t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.getIpLog", "Email=="+email))
				t.searchClientIps(chatId, email)
			case "tg_user":
				t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.getUserInfo", "Email=="+email))
				t.clientTelegramUserInfo(chatId, email)
			case "tgid_remove":
				inlineKeyboard := tu.InlineKeyboard(
					tu.InlineKeyboardRow(
						tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.cancel")).WithCallbackData(t.encodeQuery("tgid_cancel "+email)),
					),
					tu.InlineKeyboardRow(
						tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.confirmRemoveTGUser")).WithCallbackData(t.encodeQuery("tgid_remove_c "+email)),
					),
				)
				t.editMessageCallbackTgBot(chatId, callbackQuery.Message.GetMessageID(), inlineKeyboard)
			case "tgid_remove_c":
				needRestart, err := t.assignTelegramAccountUser(email, EmptyTelegramUserID)
				if err == nil {
					t.notifyPanelClientChange(needRestart)
					t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.removedTGUserSuccess", "Email=="+email))
					t.clientTelegramUserInfo(chatId, email, callbackQuery.Message.GetMessageID())
				} else {
					t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.errorOperation"))
				}
			case "toggle_enable":
				inlineKeyboard := tu.InlineKeyboard(
					tu.InlineKeyboardRow(
						tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.cancel")).WithCallbackData(t.encodeQuery("client_cancel "+email)),
					),
					tu.InlineKeyboardRow(
						tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.confirmToggle")).WithCallbackData(t.encodeQuery("toggle_enable_c "+email)),
					),
				)
				t.editMessageCallbackTgBot(chatId, callbackQuery.Message.GetMessageID(), inlineKeyboard)
			case "toggle_enable_c":
				enabled, needRestart, err := t.inboundService.ToggleClientEnableByEmail(email)
				if err == nil {
					if ids, err := (&AccountService{}).InboundIdsForEmail(email); err == nil && len(ids) > 0 {
						t.refreshTelegramMemberships(ids)
					} else {
						t.notifyPanelClientChange(needRestart)
					}
					if enabled {
						t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.enableSuccess", "Email=="+email))
					} else {
						t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.disableSuccess", "Email=="+email))
					}
					t.searchClient(chatId, email, callbackQuery.Message.GetMessageID())
				} else {
					t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.errorOperation"))
				}
			case "get_clients":
				t.telegramAccountList(chatId, "client_get_usage")
			case "add_client_group":
				id, err := strconv.Atoi(email)
				if err != nil {
					return
				}
				if i := slices.Index(t.draft.groupIDs, id); i >= 0 {
					t.draft.groupIDs = slices.Delete(t.draft.groupIDs, i, i+1)
				} else {
					t.draft.groupIDs = append(t.draft.groupIDs, id)
				}
				keyboard, err := t.telegramGroupKeyboard(t.draft.groupIDs, "add_client_group", "")
				if err != nil {
					t.sendCallbackAnswerTgBot(callbackQuery.ID, err.Error())
					return
				}
				t.sendCallbackAnswerTgBot(callbackQuery.ID, "")
				t.editMessageCallbackTgBot(chatId, callbackQuery.Message.GetMessageID(), keyboard)
			case "client_groups", "client_group_toggle":
				toggle := ""
				if dataArray[0] == "client_group_toggle" {
					if len(dataArray) != 3 {
						return
					}
					toggle, email = email, dataArray[2]
				}
				if err := t.manageTelegramGroups(chatId, callbackQuery.Message.GetMessageID(), email, toggle); err != nil {
					t.sendCallbackAnswerTgBot(callbackQuery.ID, err.Error())
				} else {
					t.sendCallbackAnswerTgBot(callbackQuery.ID, "")
				}
			}
			return
		} else {
			switch callbackQuery.Data {
			case "get_inbounds":
				t.telegramAccountList(chatId, "client_get_usage")
			case "admin_client_sub_links":
				t.telegramAccountList(chatId, "client_sub_links")
			case "admin_client_individual_links":
				t.telegramAccountList(chatId, "client_individual_links")
			case "admin_client_qr_links":
				t.telegramAccountList(chatId, "client_qr_links")
			}

		}
	}

	switch callbackQuery.Data {
	case "get_usage":
		t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.buttons.serverUsage"))
		t.getServerUsage(chatId)
	case "usage_refresh":
		t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.successfulOperation"))
		t.getServerUsage(chatId, callbackQuery.Message.GetMessageID())
	case "inbounds":
		t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.buttons.getInbounds"))
		t.SendMsgToTgbot(chatId, t.getInboundUsages())
	case "deplete_soon":
		t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.buttons.depleteSoon"))
		t.showTelegramClientList(chatId, callbackQuery.From.ID, isAdmin, "near", 0, 0)
	case "get_backup":
		t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.buttons.dbBackup"))
		t.sendBackup(chatId)
	case "client_traffic":
		tgUserID := callbackQuery.From.ID
		t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.buttons.clientUsage"))
		t.getClientUsage(chatId, tgUserID)
	case "client_sub_links", "client_individual_links", "client_qr_links":
		t.telegramUserLinkMenu(chatId, callbackQuery.From.ID, callbackQuery.Data)
	case "onlines":
		t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.buttons.onlines"))
		t.onlineClients(chatId, 0, 0)
	case "onlines_refresh":
		t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.successfulOperation"))
		t.onlineClients(chatId, 0, callbackQuery.Message.GetMessageID())
	case "add_client":
		keyboard, err := t.telegramGroupKeyboard(nil, "add_client_group", "")
		if err != nil {
			t.sendCallbackAnswerTgBot(callbackQuery.ID, err.Error())
			return
		}
		t.sendCallbackAnswerTgBot(callbackQuery.ID, "")
		t.SendMsgToTgbot(chatId, t.I18nBot("pages.groups.title"), keyboard)
	case "add_client_groups_done":
		if len(t.draft.groupIDs) == 0 {
			return
		}
		if t.draft.Email == "" {
			t.draft.Client = model.Client{ID: uuid.NewString(), Email: t.randomLowerAndNum(8),
				SubID: t.randomLowerAndNum(16), Security: "auto", Enable: true}
		}
		inbound, _ := t.draftInbound()
		description, err := t.BuildInboundClientDataMessage(inbound.Remark, inbound.Protocol)
		if err != nil {
			t.sendCallbackAnswerTgBot(callbackQuery.ID, err.Error())
			return
		}
		t.sendCallbackAnswerTgBot(callbackQuery.ID, "")
		t.addClient(chatId, description, callbackQuery.Message.GetMessageID())
	case "add_client_ch_default_email":
		t.deleteMessageTgBot(chatId, callbackQuery.Message.GetMessageID())
		t.userStates[chatId] = "awaiting_email"
		cancel_btn_markup := tu.InlineKeyboard(
			tu.InlineKeyboardRow(
				tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.use_default")).WithCallbackData("add_client_default_info"),
			),
		)
		prompt_message := t.I18nBot("tgbot.messages.email_prompt", "ClientEmail=="+t.draft.Email)
		t.SendMsgToTgbot(chatId, prompt_message, cancel_btn_markup)
	case "add_client_ch_default_id":
		t.deleteMessageTgBot(chatId, callbackQuery.Message.GetMessageID())
		t.userStates[chatId] = "awaiting_id"
		cancel_btn_markup := tu.InlineKeyboard(
			tu.InlineKeyboardRow(
				tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.use_default")).WithCallbackData("add_client_default_info"),
			),
		)
		prompt_message := t.I18nBot("tgbot.messages.id_prompt", "ClientId=="+t.draft.ID)
		t.SendMsgToTgbot(chatId, prompt_message, cancel_btn_markup)
	case "add_client_ch_default_pass_tr":
		t.deleteMessageTgBot(chatId, callbackQuery.Message.GetMessageID())
		t.userStates[chatId] = "awaiting_password_tr"
		cancel_btn_markup := tu.InlineKeyboard(
			tu.InlineKeyboardRow(
				tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.use_default")).WithCallbackData("add_client_default_info"),
			),
		)
		prompt_message := t.I18nBot("tgbot.messages.pass_prompt", "ClientPassword=="+t.draft.trojanPassword)
		t.SendMsgToTgbot(chatId, prompt_message, cancel_btn_markup)
	case "add_client_ch_default_pass_sh":
		t.deleteMessageTgBot(chatId, callbackQuery.Message.GetMessageID())
		t.userStates[chatId] = "awaiting_password_sh"
		cancel_btn_markup := tu.InlineKeyboard(
			tu.InlineKeyboardRow(
				tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.use_default")).WithCallbackData("add_client_default_info"),
			),
		)
		prompt_message := t.I18nBot("tgbot.messages.pass_prompt", "ClientPassword=="+t.draft.shadowsocksPassword)
		t.SendMsgToTgbot(chatId, prompt_message, cancel_btn_markup)
	case "add_client_ch_default_comment":
		t.deleteMessageTgBot(chatId, callbackQuery.Message.GetMessageID())
		t.userStates[chatId] = "awaiting_comment"
		cancel_btn_markup := tu.InlineKeyboard(
			tu.InlineKeyboardRow(
				tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.use_default")).WithCallbackData("add_client_default_info"),
			),
		)
		prompt_message := t.I18nBot("tgbot.messages.comment_prompt", "ClientComment=="+t.draft.Comment)
		t.SendMsgToTgbot(chatId, prompt_message, cancel_btn_markup)
	case "add_client_ch_default_traffic":
		inlineKeyboard := tu.InlineKeyboard(
			tu.InlineKeyboardRow(
				tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.cancel")).WithCallbackData(t.encodeQuery("add_client_default_traffic_exp")),
			),
			tu.InlineKeyboardRow(
				tu.InlineKeyboardButton(t.I18nBot("tgbot.unlimited")).WithCallbackData(t.encodeQuery("add_client_limit_traffic_c 0")),
				tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.custom")).WithCallbackData(t.encodeQuery("add_client_limit_traffic_in 0")),
			),
			tu.InlineKeyboardRow(
				tu.InlineKeyboardButton("1 GB").WithCallbackData(t.encodeQuery("add_client_limit_traffic_c 1")),
				tu.InlineKeyboardButton("5 GB").WithCallbackData(t.encodeQuery("add_client_limit_traffic_c 5")),
				tu.InlineKeyboardButton("10 GB").WithCallbackData(t.encodeQuery("add_client_limit_traffic_c 10")),
			),
			tu.InlineKeyboardRow(
				tu.InlineKeyboardButton("20 GB").WithCallbackData(t.encodeQuery("add_client_limit_traffic_c 20")),
				tu.InlineKeyboardButton("30 GB").WithCallbackData(t.encodeQuery("add_client_limit_traffic_c 30")),
				tu.InlineKeyboardButton("40 GB").WithCallbackData(t.encodeQuery("add_client_limit_traffic_c 40")),
			),
			tu.InlineKeyboardRow(
				tu.InlineKeyboardButton("50 GB").WithCallbackData(t.encodeQuery("add_client_limit_traffic_c 50")),
				tu.InlineKeyboardButton("60 GB").WithCallbackData(t.encodeQuery("add_client_limit_traffic_c 60")),
				tu.InlineKeyboardButton("80 GB").WithCallbackData(t.encodeQuery("add_client_limit_traffic_c 80")),
			),
			tu.InlineKeyboardRow(
				tu.InlineKeyboardButton("100 GB").WithCallbackData(t.encodeQuery("add_client_limit_traffic_c 100")),
				tu.InlineKeyboardButton("150 GB").WithCallbackData(t.encodeQuery("add_client_limit_traffic_c 150")),
				tu.InlineKeyboardButton("200 GB").WithCallbackData(t.encodeQuery("add_client_limit_traffic_c 200")),
			),
		)
		t.editMessageCallbackTgBot(chatId, callbackQuery.Message.GetMessageID(), inlineKeyboard)
	case "add_client_ch_default_exp":
		inlineKeyboard := tu.InlineKeyboard(
			tu.InlineKeyboardRow(
				tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.cancel")).WithCallbackData(t.encodeQuery("add_client_default_traffic_exp")),
			),
			tu.InlineKeyboardRow(
				tu.InlineKeyboardButton(t.I18nBot("tgbot.unlimited")).WithCallbackData(t.encodeQuery("add_client_reset_exp_c 0")),
				tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.custom")).WithCallbackData(t.encodeQuery("add_client_reset_exp_in 0")),
			),
			tu.InlineKeyboardRow(
				tu.InlineKeyboardButton(t.I18nBot("tgbot.add")+" 7 "+t.I18nBot("tgbot.days")).WithCallbackData(t.encodeQuery("add_client_reset_exp_c 7")),
				tu.InlineKeyboardButton(t.I18nBot("tgbot.add")+" 10 "+t.I18nBot("tgbot.days")).WithCallbackData(t.encodeQuery("add_client_reset_exp_c 10")),
			),
			tu.InlineKeyboardRow(
				tu.InlineKeyboardButton(t.I18nBot("tgbot.add")+" 14 "+t.I18nBot("tgbot.days")).WithCallbackData(t.encodeQuery("add_client_reset_exp_c 14")),
				tu.InlineKeyboardButton(t.I18nBot("tgbot.add")+" 20 "+t.I18nBot("tgbot.days")).WithCallbackData(t.encodeQuery("add_client_reset_exp_c 20")),
			),
			tu.InlineKeyboardRow(
				tu.InlineKeyboardButton(t.I18nBot("tgbot.add")+" 1 "+t.I18nBot("tgbot.month")).WithCallbackData(t.encodeQuery("add_client_reset_exp_c 30")),
				tu.InlineKeyboardButton(t.I18nBot("tgbot.add")+" 3 "+t.I18nBot("tgbot.months")).WithCallbackData(t.encodeQuery("add_client_reset_exp_c 90")),
			),
			tu.InlineKeyboardRow(
				tu.InlineKeyboardButton(t.I18nBot("tgbot.add")+" 6 "+t.I18nBot("tgbot.months")).WithCallbackData(t.encodeQuery("add_client_reset_exp_c 180")),
				tu.InlineKeyboardButton(t.I18nBot("tgbot.add")+" 12 "+t.I18nBot("tgbot.months")).WithCallbackData(t.encodeQuery("add_client_reset_exp_c 365")),
			),
		)
		t.editMessageCallbackTgBot(chatId, callbackQuery.Message.GetMessageID(), inlineKeyboard)
	case "add_client_ch_default_ip_limit":
		inlineKeyboard := tu.InlineKeyboard(
			tu.InlineKeyboardRow(
				tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.cancel")).WithCallbackData(t.encodeQuery("add_client_default_ip_limit")),
			),
			tu.InlineKeyboardRow(
				tu.InlineKeyboardButton(t.I18nBot("tgbot.unlimited")).WithCallbackData(t.encodeQuery("add_client_ip_limit_c 0")),
				tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.custom")).WithCallbackData(t.encodeQuery("add_client_ip_limit_in 0")),
			),
			tu.InlineKeyboardRow(
				tu.InlineKeyboardButton("1").WithCallbackData(t.encodeQuery("add_client_ip_limit_c 1")),
				tu.InlineKeyboardButton("2").WithCallbackData(t.encodeQuery("add_client_ip_limit_c 2")),
			),
			tu.InlineKeyboardRow(
				tu.InlineKeyboardButton("3").WithCallbackData(t.encodeQuery("add_client_ip_limit_c 3")),
				tu.InlineKeyboardButton("4").WithCallbackData(t.encodeQuery("add_client_ip_limit_c 4")),
			),
			tu.InlineKeyboardRow(
				tu.InlineKeyboardButton("5").WithCallbackData(t.encodeQuery("add_client_ip_limit_c 5")),
				tu.InlineKeyboardButton("6").WithCallbackData(t.encodeQuery("add_client_ip_limit_c 6")),
				tu.InlineKeyboardButton("7").WithCallbackData(t.encodeQuery("add_client_ip_limit_c 7")),
			),
			tu.InlineKeyboardRow(
				tu.InlineKeyboardButton("8").WithCallbackData(t.encodeQuery("add_client_ip_limit_c 8")),
				tu.InlineKeyboardButton("9").WithCallbackData(t.encodeQuery("add_client_ip_limit_c 9")),
				tu.InlineKeyboardButton("10").WithCallbackData(t.encodeQuery("add_client_ip_limit_c 10")),
			),
		)
		t.editMessageCallbackTgBot(chatId, callbackQuery.Message.GetMessageID(), inlineKeyboard)
	case "add_client_default_info":
		t.deleteMessageTgBot(chatId, callbackQuery.Message.GetMessageID())
		t.SendMsgToTgbotDeleteAfter(chatId, t.I18nBot("tgbot.messages.using_default_value"), 3, tu.ReplyKeyboardRemove())
		delete(t.userStates, chatId)
		inbound, err := t.draftInbound()
		if err != nil {
			t.SendMsgToTgbot(chatId, t.I18nBot("tgbot.answers.getInboundsFailed"))
			return
		}
		message_text, _ := t.BuildInboundClientDataMessage(inbound.Remark, inbound.Protocol)
		t.addClient(chatId, message_text)
	case "add_client_cancel":
		delete(t.userStates, chatId)
		t.deleteMessageTgBot(chatId, callbackQuery.Message.GetMessageID())
		t.SendMsgToTgbotDeleteAfter(chatId, t.I18nBot("tgbot.messages.cancel"), 3, tu.ReplyKeyboardRemove())
	case "add_client_default_traffic_exp":
		messageId := callbackQuery.Message.GetMessageID()
		inbound, err := t.draftInbound()
		if err != nil {
			t.sendCallbackAnswerTgBot(callbackQuery.ID, err.Error())
			return
		}
		message_text, err := t.BuildInboundClientDataMessage(inbound.Remark, inbound.Protocol)
		if err != nil {
			t.sendCallbackAnswerTgBot(callbackQuery.ID, err.Error())
			return
		}
		t.addClient(chatId, message_text, messageId)
		t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.canceled", "Email=="+t.draft.Email))
	case "add_client_default_ip_limit":
		messageId := callbackQuery.Message.GetMessageID()
		inbound, err := t.draftInbound()
		if err != nil {
			t.sendCallbackAnswerTgBot(callbackQuery.ID, err.Error())
			return
		}
		message_text, err := t.BuildInboundClientDataMessage(inbound.Remark, inbound.Protocol)
		if err != nil {
			t.sendCallbackAnswerTgBot(callbackQuery.ID, err.Error())
			return
		}
		t.addClient(chatId, message_text, messageId)
		t.sendCallbackAnswerTgBot(callbackQuery.ID, t.I18nBot("tgbot.answers.canceled", "Email=="+t.draft.Email))
	case "add_client_submit_disable":
		t.draft.Enable = false
		_, err := t.SubmitAddClient()
		if err != nil {
			errorMessage := fmt.Sprintf("%v", err)
			t.SendMsgToTgbot(chatId, t.I18nBot("tgbot.messages.error_add_client", "error=="+errorMessage), tu.ReplyKeyboardRemove())
		} else {
			t.deleteMessageTgBot(chatId, callbackQuery.Message.GetMessageID())
			t.SendMsgToTgbot(chatId, t.I18nBot("tgbot.answers.successfulOperation"), tu.ReplyKeyboardRemove())
			t.sendClientIndividualLinks(chatId, t.draft.Email)
			t.sendClientQRLinks(chatId, t.draft.Email)
		}
	case "add_client_submit_enable":
		t.draft.Enable = true
		_, err := t.SubmitAddClient()
		if err != nil {
			errorMessage := fmt.Sprintf("%v", err)
			t.SendMsgToTgbot(chatId, t.I18nBot("tgbot.messages.error_add_client", "error=="+errorMessage), tu.ReplyKeyboardRemove())
		} else {
			t.deleteMessageTgBot(chatId, callbackQuery.Message.GetMessageID())
			t.SendMsgToTgbot(chatId, t.I18nBot("tgbot.answers.successfulOperation"), tu.ReplyKeyboardRemove())
			t.sendClientIndividualLinks(chatId, t.draft.Email)
			t.sendClientQRLinks(chatId, t.draft.Email)
		}
	case "get_sorted_traffic_usage_report":
		t.sendCallbackAnswerTgBot(callbackQuery.ID, "")
		t.showTelegramClientList(chatId, callbackQuery.From.ID, isAdmin, "sorted", 0, 0)
	default:
		if after, ok := strings.CutPrefix(callbackQuery.Data, "client_sub_links "); ok {
			email := after
			if !t.telegramSubscriptionOwnedBy(email, callbackQuery.From.ID) {
				t.sendClientIndividualLinks(chatId, email)
				return
			}
			t.sendClientSubLinks(chatId, email)
			return
		}
		if after, ok := strings.CutPrefix(callbackQuery.Data, "client_individual_links "); ok {
			email := after
			t.sendClientIndividualLinks(chatId, email)
			return
		}
		if after, ok := strings.CutPrefix(callbackQuery.Data, "client_qr_links "); ok {
			email := after
			t.sendClientQRLinks(chatId, email)
			return
		}
	}
}

// BuildInboundClientDataMessage builds a message with client data for the given inbound and protocol.
func (t *Tgbot) BuildInboundClientDataMessage(inbound_remark string, protocol model.Protocol) (string, error) {
	var message string

	currentTime := time.Now()
	timestampMillis := currentTime.UnixNano() / int64(time.Millisecond)

	expiryTime := ""
	diff := t.draft.ExpiryTime/1000 - timestampMillis
	if t.draft.ExpiryTime == 0 {
		expiryTime = t.I18nBot("tgbot.unlimited")
	} else if diff > 172800 {
		expiryTime = t.formatMessageTime(time.Unix((t.draft.ExpiryTime / 1000), 0))
	} else if t.draft.ExpiryTime < 0 {
		expiryTime = fmt.Sprintf("%d %s", t.draft.ExpiryTime/-86400000, t.I18nBot("tgbot.days"))
	} else {
		expiryTime = fmt.Sprintf("%d %s", diff/3600, t.I18nBot("tgbot.hours"))
	}

	traffic_value := ""
	if t.draft.TotalGB == 0 {
		traffic_value = "♾️ Unlimited(Reset)"
	} else {
		traffic_value = common.FormatTraffic(t.draft.TotalGB)
	}

	ip_limit := ""
	if t.draft.LimitIP == 0 {
		ip_limit = "♾️ Unlimited(Reset)"
	} else {
		ip_limit = fmt.Sprint(t.draft.LimitIP)
	}

	switch protocol {
	case model.VMESS, model.VLESS:
		message = t.I18nBot("tgbot.messages.inbound_client_data_id", "InboundRemark=="+html.EscapeString(inbound_remark), "ClientId=="+html.EscapeString(t.draft.ID), "ClientEmail=="+html.EscapeString(t.draft.Email), "ClientTraffic=="+traffic_value, "ClientExp=="+expiryTime, "IpLimit=="+ip_limit, "ClientComment=="+html.EscapeString(t.draft.Comment))

	case model.Trojan:
		message = t.I18nBot("tgbot.messages.inbound_client_data_pass", "InboundRemark=="+html.EscapeString(inbound_remark), "ClientPass=="+html.EscapeString(t.draft.trojanPassword), "ClientEmail=="+html.EscapeString(t.draft.Email), "ClientTraffic=="+traffic_value, "ClientExp=="+expiryTime, "IpLimit=="+ip_limit, "ClientComment=="+html.EscapeString(t.draft.Comment))

	case model.Shadowsocks:
		message = t.I18nBot("tgbot.messages.inbound_client_data_pass", "InboundRemark=="+html.EscapeString(inbound_remark), "ClientPass=="+html.EscapeString(t.draft.shadowsocksPassword), "ClientEmail=="+html.EscapeString(t.draft.Email), "ClientTraffic=="+traffic_value, "ClientExp=="+expiryTime, "IpLimit=="+ip_limit, "ClientComment=="+html.EscapeString(t.draft.Comment))

	default:
		return "", errors.New("unknown protocol")
	}

	return message, nil
}

// BuildJSONForProtocol builds a JSON string for the given protocol with client data.
func (t *Tgbot) BuildJSONForProtocol(protocol model.Protocol) (string, error) {
	client := t.draft.Client
	switch protocol {
	case model.VMESS, model.VLESS:
	case model.Trojan:
		client.ID, client.Password = "", t.draft.trojanPassword
	case model.Shadowsocks:
		client.ID, client.Password = "", t.draft.shadowsocksPassword
	default:
		return "", errors.New("unknown protocol")
	}
	data, err := json.Marshal(struct {
		Clients []model.Client `json:"clients"`
	}{Clients: []model.Client{client}})
	return string(data), err
}

// SubmitAddClient submits the client addition request to the inbound service.
func (t *Tgbot) SubmitAddClient() (bool, error) {
	if t.draft == nil || len(t.draft.groupIDs) == 0 {
		return false, errors.New(t.I18nBot("tgbot.commands.pleaseChoose"))
	}
	touched, err := t.createGroupedTelegramAccount()
	if err != nil {
		return false, err
	}
	t.draft.groupIDs = nil
	t.refreshTelegramMemberships(touched)
	return len(touched) != 0, nil
}

func (t *Tgbot) notifyPanelClientChange(needRestart bool) {
	if needRestart {
		t.xrayService.SetToNeedRestart()
	}
	websocket.BroadcastInvalidate(websocket.MessageTypeInbounds)
}

// checkAdmin checks if the given Telegram ID is an admin.
func checkAdmin(tgId int64) bool {
	for _, adminId := range adminIds {
		if adminId == tgId {
			return true
		}
	}
	return false
}

const telegramMainMenu = "main_menu"

func (t *Tgbot) withMainMenu(keyboard *telego.InlineKeyboardMarkup) *telego.InlineKeyboardMarkup {
	var rows [][]telego.InlineKeyboardButton
	if keyboard != nil {
		for _, current := range keyboard.InlineKeyboard {
			row := slices.Clone(current)
			if t.draft != nil {
				for i := range row {
					action, err := t.decodeQuery(row[i].CallbackData)
					if err == nil && strings.HasPrefix(action, "add_client_") {
						row[i].CallbackData = t.encodeQuery("draft:" + t.draft.token + ":" + row[i].CallbackData)
					}
				}
			}
			rows = append(rows, row)
		}
	}
	return tu.InlineKeyboard(append(rows, tu.InlineKeyboardRow(
		tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.mainMenu")).WithCallbackData(telegramMainMenu),
	))...)
}

// SendAnswer sends the main menu for the current user.
func (t *Tgbot) SendAnswer(chatId int64, msg string, isAdmin bool) {
	if !linkedTelegramCommandAllowed(database.GetDB(), chatId, telegramFeatureMenu) {
		return
	}
	t.SendMsgToTgbot(chatId, msg, t.telegramMainKeyboard(isAdmin, chatId))
}

func (t *Tgbot) telegramMainKeyboard(isAdmin bool, chatIDs ...int64) *telego.InlineKeyboardMarkup {
	numericKeyboard := tu.InlineKeyboard(
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.SortedTrafficUsageReport")).WithCallbackData(t.encodeQuery("get_sorted_traffic_usage_report")),
		),
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.serverUsage")).WithCallbackData(t.encodeQuery("get_usage")),
		),
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.dbBackup")).WithCallbackData(t.encodeQuery("get_backup")),
		),
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.getInbounds")).WithCallbackData(t.encodeQuery("inbounds")),
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.depleteSoon")).WithCallbackData(t.encodeQuery("deplete_soon")),
		),
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.onlines")).WithCallbackData(t.encodeQuery("onlines")),
		),
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.allClients")).WithCallbackData(t.encodeQuery("get_inbounds")),
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.addClient")).WithCallbackData(t.encodeQuery("add_client")),
		),
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton(t.I18nBot("pages.settings.subSettings")).WithCallbackData(t.encodeQuery("admin_client_sub_links")),
			tu.InlineKeyboardButton(t.I18nBot("tgbot.connectionMenu")).WithCallbackData(t.encodeQuery("connection_clients")),
		),
		// TODOOOOOOOOOOOOOO: Add restart button here.
	)
	numericKeyboardClient := tu.InlineKeyboard(
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.clientUsage")).WithCallbackData(t.encodeQuery("client_traffic")),
		),
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton(t.I18nBot("pages.settings.subSettings")).WithCallbackData(t.encodeQuery("client_sub_links")),
			tu.InlineKeyboardButton(t.I18nBot("tgbot.connectionMenu")).WithCallbackData(t.encodeQuery("connection_clients")),
		),
	)

	keyboard := numericKeyboardClient
	if isAdmin {
		keyboard = numericKeyboard
	}
	advertisement := t.brandAdvertisement()
	if len(chatIDs) > 0 && !isAdmin {
		brand := t.telegramBrandForChat(chatIDs[0])
		advertisement = ""
		if brand.complete() {
			advertisement = brand.Advertisement
		}
	}
	if len(chatIDs) > 0 && database.GetDB() != nil {
		if actor, err := campaignActor(database.GetDB(), chatIDs[0]); err == nil && TelegramManagerFeatures(database.GetDB(), actor)&(TelegramFeatureSingle|TelegramFeatureGroup) != 0 {
			keyboard.InlineKeyboard = append(keyboard.InlineKeyboard, tu.InlineKeyboardRow(
				tu.InlineKeyboardButton("ارسال پیام به مشتریان").WithCallbackData(campaignMenu),
			))
		}

		if actor, err := telegramManagerActor(database.GetDB(), chatIDs[0]); err == nil && TelegramManagerFeatures(database.GetDB(), actor)&(TelegramFeatureBrand|TelegramFeatureSupport|TelegramFeatureIntroduction) != 0 {
			keyboard.InlineKeyboard = append(keyboard.InlineKeyboard, tu.InlineKeyboardRow(
				tu.InlineKeyboardButton("مدیریت برند").WithCallbackData(telegramManagerMenu),
			))
		}
	}
	if advertisement != "" {
		keyboard.InlineKeyboard = append(keyboard.InlineKeyboard, tu.InlineKeyboardRow(
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.brandAdvertisement")).WithCallbackData(telegramBrandAdvertisement),
		))
	}
	return keyboard
}

// SendMsgToTgbot sends a message to the Telegram bot with optional reply markup.

// SendQuotaRenewalNotices delivers queued reseller quota renewals at most once.
// The database claim moves pending -> unknown before the network call. Any crash
// or ambiguous Telegram error therefore requires explicit manual reconciliation;
// this worker never automatically retries an attempted message.
func (t *Tgbot) SendQuotaRenewalNotices() {
	tgBotMutex.Lock()
	running, client := isRunning, bot
	// Capture the admin set while holding the same mutex used by bot lifecycle.
	// adminIds is process-global and only read here after the lock is released.
	chatIsAdmin := slices.Clone(adminIds)
	tgBotMutex.Unlock()
	if !running || client == nil {
		return
	}

	for i := 0; i < 10; i++ {
		notice, err := database.ClaimNextQuotaRenewalNotice(database.GetDB(), time.Now().Unix())
		if err != nil {
			logger.Warning("claim quota renewal Telegram notice:", err)
			return
		}
		if notice == nil {
			return
		}
		msg := ""
		if notice.Kind == "allocation_auto_renew" {
			msg = fmt.Sprintf("<b>Quota allocation auto-renewed</b>\nQuota: %s\nClient: %s",
				html.EscapeString(notice.QuotaName), html.EscapeString(notice.AccountEmail))
			if notice.AmountBytes > 0 {
				msg += fmt.Sprintf("\nAdded: %.2f GiB", float64(notice.AmountBytes)/(1<<30))
			}
			if notice.ExpiresAt > 0 {
				msg += "\nExpires: " + html.EscapeString(t.formatMessageTime(time.Unix(notice.ExpiresAt, 0)))
			} else {
				msg += "\nValidity: unlimited"
			}
		} else {
			msg = fmt.Sprintf("<b>Quota credit renewed</b>\nQuota: %s\nAdded: %.2f GiB",
				html.EscapeString(notice.QuotaName), float64(notice.AmountBytes)/(1<<30))
		}
		if notice.RecipientTelegramID > 0 && !slices.Contains(chatIsAdmin, notice.RecipientTelegramID) {
			msg += t.telegramBrandForChat(notice.RecipientTelegramID).footer(t.I18nBot("tgbot.supportContact"))
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		_, sendErr := client.SendMessage(ctx, &telego.SendMessageParams{
			ChatID: tu.ID(notice.RecipientTelegramID), Text: msg, ParseMode: "HTML",
		})
		cancel()
		if sendErr != nil {
			if err := database.RecordQuotaRenewalNoticeError(database.GetDB(), notice.Id, sendErr.Error()); err != nil {
				logger.Warning("record quota renewal Telegram delivery error:", err)
			}
			logger.Warningf("quota renewal Telegram notice %d delivery is unknown: %v", notice.Id, sendErr)
			continue
		}
		if err := database.MarkQuotaRenewalNoticeSent(database.GetDB(), notice.Id, time.Now().Unix()); err != nil {
			// The message may already have arrived. Leave the durable row unknown;
			// never resend merely because the success acknowledgement could not persist.
			logger.Warningf("quota renewal Telegram notice %d was sent but state update failed: %v", notice.Id, err)
		}
	}
}

// SendQuotaNotifications evaluates threshold alerts and delivers pending
// QuotaNotification records through the existing main Telegram bot.
func (t *Tgbot) SendQuotaNotifications() (int, int, error) {
	db := database.GetDB()
	if db == nil {
		return 0, 0, nil
	}
	if _, err := database.EvaluateQuotaThresholdAlerts(db, time.Now().Unix()); err != nil {
		logger.Warning("evaluate quota threshold alerts:", err)
	}
	tgBotMutex.Lock()
	running, client := isRunning, bot
	chatIsAdmin := slices.Clone(adminIds)
	tgBotMutex.Unlock()
	if !running || client == nil {
		return 0, 0, errors.New("telegram bot is not running")
	}
	if _, recErr := database.RecoverStaleSendingQuotaNotifications(db, 2*time.Minute); recErr != nil {
		logger.Warning("recover stale sending quota notifications:", recErr)
	}
	return database.DispatchPendingQuotaNotifications(db, 25, func(n model.QuotaNotification) error {
		msg := fmt.Sprintf("<b>%s</b>\n<pre>%s</pre>", html.EscapeString(n.Title), html.EscapeString(n.Message))
		if n.RecipientTelegramID > 0 && !slices.Contains(chatIsAdmin, n.RecipientTelegramID) {
			msg += t.telegramBrandForChat(n.RecipientTelegramID).footer(t.I18nBot("tgbot.supportContact"))
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, err := client.SendMessage(ctx, &telego.SendMessageParams{
			ChatID: tu.ID(n.RecipientTelegramID), Text: msg, ParseMode: "HTML",
		})
		return err
	})
}

func (t *Tgbot) SendMsgToTgbot(chatId int64, msg string, replyMarkup ...telego.ReplyMarkup) {
	tgBotMutex.Lock()
	running, client := isRunning, bot
	isAdmin := slices.Contains(adminIds, chatId)
	tgBotMutex.Unlock()
	if !running || client == nil {
		return
	}

	if msg == "" {
		logger.Info("[tgbot] message is empty!")
		return
	}

	if chatId > 0 && !isAdmin {
		msg += t.telegramBrandForChat(chatId).footer(t.I18nBot("tgbot.supportContact"))
	}

	var allMessages []string
	limit := 2000

	// paging message if it is big
	if len(msg) > limit {
		messages := strings.Split(msg, "\r\n\r\n")
		lastIndex := -1

		for _, message := range messages {
			if (len(allMessages) == 0) || (len(allMessages[lastIndex])+len(message) > limit) {
				allMessages = append(allMessages, message)
				lastIndex++
			} else {
				allMessages[lastIndex] += "\r\n\r\n" + message
			}
		}
		if strings.TrimSpace(allMessages[len(allMessages)-1]) == "" {
			allMessages = allMessages[:len(allMessages)-1]
		}
	} else {
		allMessages = append(allMessages, msg)
	}
	for n, message := range allMessages {
		params := telego.SendMessageParams{
			ChatID:    tu.ID(chatId),
			Text:      message,
			ParseMode: "HTML",
		}
		// only add replyMarkup to last message
		if n == len(allMessages)-1 {
			if len(replyMarkup) > 0 {
				params.ReplyMarkup = replyMarkup[0]
			}
			if keyboard, ok := params.ReplyMarkup.(*telego.InlineKeyboardMarkup); ok || (params.ReplyMarkup == nil && t.userStates != nil) {
				params.ReplyMarkup = t.withMainMenu(keyboard)
			}
		}

		// Retry logic with exponential backoff for connection errors
		maxRetries := 3
		for attempt := range maxRetries {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			_, err := client.SendMessage(ctx, &params)
			cancel()

			if err == nil {
				break // Success
			}

			// Check if error is a connection error
			errStr := err.Error()
			isConnectionError := strings.Contains(errStr, "connection") ||
				strings.Contains(errStr, "timeout") ||
				strings.Contains(errStr, "closed")

			if isConnectionError && attempt < maxRetries-1 {
				// Exponential backoff: 1s, 2s, 4s
				backoff := time.Duration(1<<uint(attempt)) * time.Second
				logger.Warningf("Connection error sending telegram message (attempt %d/%d), retrying in %v: %v",
					attempt+1, maxRetries, backoff, err)
				time.Sleep(backoff)
			} else {
				logger.Warning("Error sending telegram message:", err)
				break
			}
		}

		// Reduced delay to improve performance (only needed for rate limiting)
		if n < len(allMessages)-1 { // Only delay between messages, not after the last one
			time.Sleep(100 * time.Millisecond)
		}
	}
}

type telegramSubscriptionURLs struct {
	page, json, clash string
}

func (t *Tgbot) buildSubscriptionURLs(email string) (telegramSubscriptionURLs, error) {
	traffic, err := t.telegramAccountTraffic(email)
	if err != nil || traffic == nil || traffic.SubId == "" {
		return telegramSubscriptionURLs{}, errors.New(t.I18nBot("tgbot.noResult"))
	}
	enabled, err := t.settingService.GetSubEnable()
	if err != nil || !enabled {
		return telegramSubscriptionURLs{}, errors.New(t.I18nBot("tgbot.noResult"))
	}
	account, err := (&AccountService{}).GetAccountByEmail(email)
	if err != nil {
		return telegramSubscriptionURLs{}, err
	}
	if account != nil {
		ids, err := (&AccountService{}).InboundIdsForEmail(email)
		if err != nil || len(ids) == 0 {
			return telegramSubscriptionURLs{}, errors.New(t.I18nBot("tgbot.noResult"))
		}
	}

	host, _ := t.settingService.GetSubDomain()
	port, _ := t.settingService.GetSubPort()
	key, _ := t.settingService.GetSubKeyFile()
	cert, _ := t.settingService.GetSubCertFile()
	scheme, standardPort := "http", 80
	if key != "" && cert != "" {
		scheme, standardPort = "https", 443
	}
	if host == "" {
		host, _ = t.settingService.GetWebDomain()
	}
	if host == "" {
		host = hostname
	}
	if host == "" {
		host = "localhost"
	}
	if port != standardPort {
		host = net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(port))
	} else if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		host = "[" + host + "]"
	}

	build := func(override, path string) (string, error) {
		if override == "" {
			override = (&url.URL{Scheme: scheme, Host: host, Path: path}).String()
		}
		return url.JoinPath(override, url.PathEscape(traffic.SubId))
	}
	pageURI, _ := t.settingService.GetSubURI()
	pagePath, _ := t.settingService.GetSubPath()
	links := telegramSubscriptionURLs{}
	links.page, err = build(pageURI, pagePath)
	if err != nil {
		return links, err
	}
	if enabled, _ := t.settingService.GetSubJsonEnable(); enabled {
		uri, _ := t.settingService.GetSubJsonURI()
		path, _ := t.settingService.GetSubJsonPath()
		links.json, err = build(uri, path)
		if err != nil {
			return links, err
		}
	}
	if enabled, _ := t.settingService.GetSubClashEnable(); enabled {
		uri, _ := t.settingService.GetSubClashURI()
		path, _ := t.settingService.GetSubClashPath()
		links.clash, err = build(uri, path)
	}
	return links, err
}

// sendClientSubLinks sends the subscription links for the client to the chat.
func (t *Tgbot) sendClientSubLinks(chatId int64, email string) {
	links, err := t.buildSubscriptionURLs(email)
	if err != nil {
		t.SendMsgToTgbot(chatId, t.I18nBot("tgbot.answers.errorOperation")+"\r\n"+err.Error())
		return
	}
	msg := t.I18nBot("subscription.title") + "\r\n<code>" + html.EscapeString(links.page) + "</code>"
	if links.json != "" {
		msg += "\r\n\r\nJSON\r\n<code>" + html.EscapeString(links.json) + "</code>"
	}
	if links.clash != "" {
		msg += "\r\n\r\nClash / Mihomo\r\n<code>" + html.EscapeString(links.clash) + "</code>"
	}
	inlineKeyboard := tu.InlineKeyboard(
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton(t.I18nBot("tgbot.connectionMenu")).WithCallbackData(t.encodeQuery("connection_inbounds " + email)),
		),
	)
	t.SendMsgToTgbot(chatId, msg, inlineKeyboard)
}

func (t *Tgbot) telegramIndividualLinks(email string) ([]string, error) {
	traffic, err := t.telegramAccountTraffic(email)
	if err != nil || traffic == nil || traffic.SubId == "" {
		return nil, errors.New(t.I18nBot("tgbot.noResult"))
	}
	renderer, ok := global.GetSubServer().(interface {
		TelegramAccountLinks(subID, email, host string) ([]string, error)
	})
	if !ok {
		return nil, errors.New(t.I18nBot("tgbot.noResult"))
	}
	// Use the public subscription host when present, falling back to the
	// same configured domains the subscription page uses.
	urls, _ := t.buildSubscriptionURLs(email)
	host := ""
	if endpoint, err := url.Parse(urls.page); err == nil {
		host = endpoint.Hostname()
	}
	if host == "" {
		host, _ = t.settingService.GetSubDomain()
	}
	if host == "" {
		host, _ = t.settingService.GetWebDomain()
	}
	if host == "" {
		host = hostname
	}
	links, err := renderer.TelegramAccountLinks(traffic.SubId, traffic.Email, host)
	if err != nil || len(links) == 0 {
		return nil, errors.New(t.I18nBot("tgbot.noResult"))
	}
	return links, nil
}

func (t *Tgbot) sendClientIndividualLinks(chatID int64, email string) {
	links, err := t.telegramIndividualLinks(email)
	if err != nil {
		t.SendMsgToTgbot(chatID, err.Error())
		return
	}
	for _, link := range links {
		t.SendMsgToTgbot(chatID, "<code>"+html.EscapeString(link)+"</code>")
	}
}

func (t *Tgbot) sendClientQRLinks(chatID int64, email string) {
	urls, _ := t.buildSubscriptionURLs(email)
	links, _ := t.telegramIndividualLinks(email)
	var values []string
	for _, value := range append([]string{urls.page, urls.json, urls.clash}, links...) {
		if value != "" && !slices.Contains(values, value) {
			values = append(values, value)
		}
	}
	if len(values) == 0 {
		t.SendMsgToTgbot(chatID, t.I18nBot("tgbot.noResult"))
		return
	}
	t.SendMsgToTgbot(chatID, t.I18nBot("qrCode"))
	for i, value := range values {
		png, err := qrcode.Encode(value, qrcode.Medium, 320)
		if err == nil {
			doc := tu.Document(tu.ID(chatID), tu.FileFromBytes(png, fmt.Sprintf("qr-%d.png", i+1)))
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			_, err = bot.SendDocument(ctx, doc)
			cancel()
		}
		if err != nil {
			t.SendMsgToTgbot(chatID, t.I18nBot("tgbot.answers.errorOperation"))
		}
	}
}

// SendMsgToTgbotAdmins sends a message to all admin Telegram chats.
func (t *Tgbot) SendMsgToTgbotAdmins(msg string, replyMarkup ...telego.ReplyMarkup) {
	if len(replyMarkup) > 0 {
		for _, adminId := range adminIds {
			t.SendMsgToTgbot(adminId, msg, replyMarkup[0])
		}
	} else {
		for _, adminId := range adminIds {
			t.SendMsgToTgbot(adminId, msg)
		}
	}
}

// SendReport sends a periodic report to admin chats.
func (t *Tgbot) SendReport() {
	backupEnabled, err := t.settingService.GetTgBotBackup()
	if err == nil && backupEnabled {
		if err := t.SendBackupToAdmins(); err != nil {
			t.SendMsgToTgbotAdmins(t.I18nBot("tgbot.answers.errorOperation"))
		}
		return
	}
	runTime, err := t.settingService.GetTgbotRuntime()
	if err == nil && len(runTime) > 0 {
		msg := ""
		msg += t.I18nBot("tgbot.messages.report", "RunTime=="+runTime)
		msg += t.I18nBot("tgbot.messages.datetime", "DateTime=="+t.formatMessageTime(time.Now()))
		t.SendMsgToTgbotAdmins(msg)
	}

	info := t.sendServerUsage()
	t.SendMsgToTgbotAdmins(info)

	t.sendExhaustedToAdmins()
}

// SendBackupToAdmins builds one archive for all configured operator chats.
func (t *Tgbot) SendBackupToAdmins() error {
	tgBotMutex.Lock()
	recipients := slices.Clone(adminIds)
	running := isRunning
	tgBotMutex.Unlock()
	if !running || len(recipients) == 0 {
		return errors.New("Telegram backup has no active operator chat")
	}
	data, err := t.serverService.BuildPanelBackup()
	if err != nil {
		return err
	}
	report := t.telegramBackupReport(time.Now())
	var deliveryErr error
	for i, chatID := range recipients {
		deliveryErr = errors.Join(deliveryErr, t.sendPanelBackup(chatID, data, report))
		if i < len(recipients)-1 {
			time.Sleep(time.Second)
		}
	}
	return deliveryErr
}

// sendExhaustedToAdmins sends notifications about exhausted clients to admins.
func (t *Tgbot) sendExhaustedToAdmins() {
	if !t.IsRunning() {
		return
	}
	for _, adminId := range adminIds {
		t.getExhausted(int64(adminId))
	}
}

// getServerUsage retrieves and formats server usage information.
func (t *Tgbot) getServerUsage(chatId int64, messageID ...int) string {
	info := t.prepareServerUsageInfo()

	keyboard := tu.InlineKeyboard(tu.InlineKeyboardRow(
		tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.refresh")).WithCallbackData(t.encodeQuery("usage_refresh"))))

	if len(messageID) > 0 {
		t.editMessageTgBot(chatId, messageID[0], info, keyboard)
	} else {
		t.SendMsgToTgbot(chatId, info, keyboard)
	}

	return info
}

// Send server usage without an inline keyboard
func (t *Tgbot) sendServerUsage() string {
	info := t.prepareServerUsageInfo()
	return info
}

// prepareServerUsageInfo prepares the server usage information string.
func (t *Tgbot) prepareServerUsageInfo() string {
	// Check if we have cached data first
	if cachedStats, found := t.getCachedServerStats(); found {
		return cachedStats
	}

	info, ipv4, ipv6 := "", "", ""

	// get latest status of server with caching
	if cachedStatus, found := t.getCachedStatus(); found {
		t.lastStatus = cachedStatus
	} else {
		t.lastStatus = t.serverService.GetStatus(t.lastStatus)
		t.setCachedStatus(t.lastStatus)
	}
	onlines := t.inboundService.GetOnlineClients()

	info += t.I18nBot("tgbot.messages.hostname", "Hostname=="+hostname)
	info += t.I18nBot("tgbot.messages.version", "Version=="+config.GetVersion())
	info += t.I18nBot("tgbot.messages.xrayVersion", "XrayVersion=="+fmt.Sprint(t.lastStatus.Xray.Version))

	// get ip address
	netInterfaces, err := net.Interfaces()
	if err != nil {
		logger.Error("net.Interfaces failed, err: ", err.Error())
		info += t.I18nBot("tgbot.messages.ip", "IP=="+t.I18nBot("tgbot.unknown"))
		info += "\r\n"
	} else {
		for i := range netInterfaces {
			if (netInterfaces[i].Flags & net.FlagUp) != 0 {
				addrs, _ := netInterfaces[i].Addrs()

				for _, address := range addrs {
					if ipnet, ok := address.(*net.IPNet); ok && !ipnet.IP.IsLoopback() {
						if ipnet.IP.To4() != nil {
							ipv4 += ipnet.IP.String() + " "
						} else if ipnet.IP.To16() != nil && !ipnet.IP.IsLinkLocalUnicast() {
							ipv6 += ipnet.IP.String() + " "
						}
					}
				}
			}
		}

		info += t.I18nBot("tgbot.messages.ipv4", "IPv4=="+ipv4)
		info += t.I18nBot("tgbot.messages.ipv6", "IPv6=="+ipv6)
	}

	info += t.I18nBot("tgbot.messages.serverUpTime", "UpTime=="+strconv.FormatUint(t.lastStatus.Uptime/86400, 10), "Unit=="+t.I18nBot("tgbot.days"))
	info += t.I18nBot("tgbot.messages.serverLoad", "Load1=="+strconv.FormatFloat(t.lastStatus.Loads[0], 'f', 2, 64), "Load2=="+strconv.FormatFloat(t.lastStatus.Loads[1], 'f', 2, 64), "Load3=="+strconv.FormatFloat(t.lastStatus.Loads[2], 'f', 2, 64))
	info += t.I18nBot("tgbot.messages.serverMemory", "Current=="+common.FormatTraffic(int64(t.lastStatus.Mem.Current)), "Total=="+common.FormatTraffic(int64(t.lastStatus.Mem.Total)))
	info += t.I18nBot("tgbot.messages.onlinesCount", "Count=="+fmt.Sprint(len(onlines)))
	info += t.I18nBot("tgbot.messages.tcpCount", "Count=="+strconv.Itoa(t.lastStatus.TcpCount))
	info += t.I18nBot("tgbot.messages.udpCount", "Count=="+strconv.Itoa(t.lastStatus.UdpCount))
	info += t.I18nBot("tgbot.messages.traffic", "Total=="+common.FormatTraffic(int64(t.lastStatus.NetTraffic.Sent+t.lastStatus.NetTraffic.Recv)), "Upload=="+common.FormatTraffic(int64(t.lastStatus.NetTraffic.Sent)), "Download=="+common.FormatTraffic(int64(t.lastStatus.NetTraffic.Recv)))
	info += t.I18nBot("tgbot.messages.xrayStatus", "State=="+fmt.Sprint(t.lastStatus.Xray.State))

	// Cache the complete server stats
	t.setCachedServerStats(info)

	return info
}

// UserLoginNotify sends a notification about user login attempts to admins.
func (t *Tgbot) UserLoginNotify(username, ip string, attemptedAt time.Time, status LoginStatus) {
	if !t.IsRunning() {
		return
	}

	if username == "" || ip == "" || attemptedAt.IsZero() {
		logger.Warning("UserLoginNotify failed, invalid info!")
		return
	}

	loginNotifyEnabled, err := t.settingService.GetTgBotLoginNotify()
	if err != nil || !loginNotifyEnabled {
		return
	}

	msg := ""
	switch status {
	case LoginSuccess:
		msg += t.I18nBot("tgbot.messages.loginSuccess")
		msg += t.I18nBot("tgbot.messages.hostname", "Hostname=="+hostname)
	case LoginFail:
		msg += t.I18nBot("tgbot.messages.loginFailed")
		msg += t.I18nBot("tgbot.messages.hostname", "Hostname=="+hostname)
	}
	msg += t.I18nBot("tgbot.messages.username", "Username=="+username)
	msg += t.I18nBot("tgbot.messages.ip", "IP=="+ip)
	msg += t.I18nBot("tgbot.messages.time", "Time=="+t.formatMessageTime(attemptedAt))
	t.SendMsgToTgbotAdmins(msg)
}

// getInboundUsages retrieves and formats inbound usage information.
func (t *Tgbot) getInboundUsages() string {
	var info strings.Builder
	// get traffic
	inbounds, err := t.inboundService.GetAllInbounds()
	if err != nil {
		logger.Warning("GetAllInbounds run failed:", err)
		info.WriteString(t.I18nBot("tgbot.answers.getInboundsFailed"))
	} else {
		// NOTE:If there no any sessions here,need to notify here
		// TODO:Sub-node push, automatic conversion format
		for _, inbound := range inbounds {
			info.WriteString(t.I18nBot("tgbot.messages.inbound", "Remark=="+html.EscapeString(inbound.Remark)))
			info.WriteString(t.I18nBot("tgbot.messages.port", "Port=="+strconv.Itoa(inbound.Port)))
			info.WriteString(t.I18nBot("tgbot.messages.traffic", "Total=="+common.FormatTraffic((inbound.Up+inbound.Down)), "Upload=="+common.FormatTraffic(inbound.Up), "Download=="+common.FormatTraffic(inbound.Down)))

			if inbound.ExpiryTime == 0 {
				info.WriteString(t.I18nBot("tgbot.messages.expire", "Time=="+t.I18nBot("tgbot.unlimited")))
			} else {
				info.WriteString(t.I18nBot("tgbot.messages.expire", "Time=="+t.formatMessageTime(time.Unix((inbound.ExpiryTime/1000), 0))))
			}
			info.WriteString("\r\n")
		}
	}
	return info.String()
}

// clientInfoMsg formats client information message based on traffic and flags.
func (t *Tgbot) clientInfoMsg(
	traffic *xray.ClientTraffic,
	printEnabled bool,
	printOnline bool,
	printActive bool,
	printDate bool,
	printTraffic bool,
	printRefreshed bool,
) string {
	now := time.Now().Unix()
	expiryTime := ""
	flag := false
	diff := traffic.ExpiryTime/1000 - now
	if traffic.ExpiryTime == 0 {
		expiryTime = t.I18nBot("tgbot.unlimited")
	} else if traffic.ExpiryTime < 0 {
		expiryTime = fmt.Sprintf("%d %s", traffic.ExpiryTime/-86400000, t.I18nBot("tgbot.days"))
		flag = true
	} else if diff > 172800 || diff <= 0 || !traffic.Enable {
		expiryTime = t.formatMessageTime(time.Unix((traffic.ExpiryTime / 1000), 0))
		if diff > 0 {
			days := diff / 86400
			hours := (diff % 86400) / 3600
			minutes := (diff % 3600) / 60
			remainingTime := ""
			if days > 0 {
				remainingTime += fmt.Sprintf("%d %s ", days, t.I18nBot("tgbot.days"))
			}
			if hours > 0 {
				remainingTime += fmt.Sprintf("%d %s ", hours, t.I18nBot("tgbot.hours"))
			}
			if minutes > 0 {
				remainingTime += fmt.Sprintf("%d %s", minutes, t.I18nBot("tgbot.minutes"))
			}
			expiryTime += fmt.Sprintf(" (%s)", remainingTime)
		}
	} else {
		expiryTime = fmt.Sprintf("%d %s", diff/3600, t.I18nBot("tgbot.hours"))
		flag = true
	}

	total := ""
	if traffic.Total == 0 {
		total = t.I18nBot("tgbot.unlimited")
	} else {
		total = common.FormatTraffic((traffic.Total))
	}

	active := ""
	if traffic.Enable {
		active = t.I18nBot("tgbot.messages.yes")
	} else {
		active = t.I18nBot("tgbot.messages.no")
	}

	status := t.I18nBot("tgbot.offline")
	isOnline := false
	if printOnline {
		isOnline = slices.ContainsFunc(t.inboundService.GetOnlineClients(), func(email string) bool {
			return accountKey(email) == accountKey(traffic.Email)
		})
		if isOnline {
			status = t.I18nBot("tgbot.online")
		}
	}

	output := ""
	output += t.I18nBot("tgbot.messages.email", "Email=="+html.EscapeString(traffic.Email))
	if printEnabled {
		enabled := ""
		isEnabled, err := t.inboundService.checkIsEnabledByEmail(traffic.Email)
		if err != nil {
			logger.Warning(err)
			enabled = t.I18nBot("tgbot.wentWrong")
		} else if isEnabled {
			enabled = t.I18nBot("tgbot.messages.yes")
		} else {
			enabled = t.I18nBot("tgbot.messages.no")
		}

		output += t.I18nBot("tgbot.messages.enabled", "Enable=="+enabled)
	}
	if printOnline {
		output += t.I18nBot("tgbot.messages.online", "Status=="+status)
		if !isOnline && traffic.LastOnline > 0 {
			output += t.I18nBot("tgbot.messages.lastOnline", "Time=="+t.formatMessageTime(time.UnixMilli(traffic.LastOnline)))
		}
	}
	if printActive {
		output += t.I18nBot("tgbot.messages.active", "Enable=="+active)
	}
	if printDate {
		if flag {
			output += t.I18nBot("tgbot.messages.expireIn", "Time=="+expiryTime)
		} else {
			output += t.I18nBot("tgbot.messages.expire", "Time=="+expiryTime)
		}
	}
	if printTraffic {
		output += t.I18nBot("tgbot.messages.upload", "Upload=="+common.FormatTraffic(traffic.Up))
		output += t.I18nBot("tgbot.messages.download", "Download=="+common.FormatTraffic(traffic.Down))
		output += t.I18nBot("tgbot.messages.total", "UpDown=="+common.FormatTraffic((traffic.Up+traffic.Down)), "Total=="+total)
	}
	if printTraffic {
		output += t.telegramClientRenewalDetails(traffic.Email)
	}
	if printRefreshed {
		output += t.I18nBot("tgbot.messages.refreshedOn", "Time=="+t.formatMessageTime(time.Now()))
	}

	return output
}

// getClientUsage retrieves and sends client usage information to the chat.
func (t *Tgbot) getClientUsage(chatId int64, tgUserID int64, email ...string) {
	if len(email) == 0 {
		t.showTelegramClientList(chatId, tgUserID, false, "usage", 0, 0)
		return
	}
	traffics, err := t.telegramUserAccounts(tgUserID)
	if err != nil {
		logger.Warning(err)
		msg := t.I18nBot("tgbot.wentWrong")
		t.SendMsgToTgbot(chatId, msg)
		return
	}

	if len(traffics) == 0 {
		t.SendMsgToTgbot(chatId, t.I18nBot("tgbot.answers.askToAddUserId", "TgUserID=="+strconv.FormatInt(tgUserID, 10)))
		return
	}

	for _, traffic := range traffics {
		if accountKey(traffic.Email) == accountKey(email[0]) {
			t.SendMsgToTgbot(chatId, t.clientInfoMsg(traffic, true, true, true, true, true, true))
			return
		}
	}
	t.SendMsgToTgbot(chatId, t.I18nBot("tgbot.noResult"))
}

// searchClientIps searches and sends client IP addresses for the given email.
func (t *Tgbot) searchClientIps(chatId int64, email string, messageID ...int) {
	ips, err := t.inboundService.GetInboundClientIps(email)
	if err != nil || len(ips) == 0 {
		ips = t.I18nBot("tgbot.noIpRecord")
	}

	formattedIps := ips
	if err == nil && len(ips) > 0 {
		type ipWithTimestamp struct {
			IP        string `json:"ip"`
			Timestamp int64  `json:"timestamp"`
		}

		var ipsWithTime []ipWithTimestamp
		if json.Unmarshal([]byte(ips), &ipsWithTime) == nil && len(ipsWithTime) > 0 {
			lines := make([]string, 0, len(ipsWithTime))
			for _, item := range ipsWithTime {
				if item.IP == "" {
					continue
				}
				if item.Timestamp > 0 {
					ts := t.formatMessageTime(time.Unix(item.Timestamp, 0))
					lines = append(lines, fmt.Sprintf("%s (%s)", item.IP, ts))
					continue
				}
				lines = append(lines, item.IP)
			}
			if len(lines) > 0 {
				formattedIps = strings.Join(lines, "\n")
			}
		} else {
			var oldIps []string
			if json.Unmarshal([]byte(ips), &oldIps) == nil && len(oldIps) > 0 {
				formattedIps = strings.Join(oldIps, "\n")
			}
		}
	}

	output := ""
	output += t.I18nBot("tgbot.messages.email", "Email=="+html.EscapeString(email))
	output += t.I18nBot("tgbot.messages.ips", "IPs=="+formattedIps)
	output += t.I18nBot("tgbot.messages.refreshedOn", "Time=="+t.formatMessageTime(time.Now()))

	inlineKeyboard := tu.InlineKeyboard(
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.refresh")).WithCallbackData(t.encodeQuery("ips_refresh "+email)),
		),
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.clearIPs")).WithCallbackData(t.encodeQuery("clear_ips "+email)),
		),
	)

	if len(messageID) > 0 {
		t.editMessageTgBot(chatId, messageID[0], output, inlineKeyboard)
	} else {
		t.SendMsgToTgbot(chatId, output, inlineKeyboard)
	}
}

// clientTelegramUserInfo retrieves and sends Telegram user info for the client.
func (t *Tgbot) clientTelegramUserInfo(chatId int64, email string, messageID ...int) {
	traffic, err := t.telegramAccountTraffic(email)
	if err != nil {
		logger.Warning(err)
		msg := t.I18nBot("tgbot.wentWrong")
		t.SendMsgToTgbot(chatId, msg)
		return
	}
	if traffic == nil {
		msg := t.I18nBot("tgbot.noResult")
		t.SendMsgToTgbot(chatId, msg)
		return
	}
	tgId := "None"
	account, err := (&AccountService{}).GetAccountByEmail(email)
	if err != nil {
		t.SendMsgToTgbot(chatId, t.I18nBot("tgbot.answers.errorOperation"))
		return
	}
	if account != nil && account.TgID != 0 {
		tgId = strconv.FormatInt(account.TgID, 10)
	} else if account == nil {
		if _, client, err := t.inboundService.GetClientByEmail(email); err == nil && client != nil && client.TgID != 0 {
			tgId = strconv.FormatInt(client.TgID, 10)
		}
	}

	output := ""
	output += t.I18nBot("tgbot.messages.email", "Email=="+html.EscapeString(email))
	output += t.I18nBot("tgbot.messages.TGUser", "TelegramID=="+tgId)
	output += t.I18nBot("tgbot.messages.refreshedOn", "Time=="+t.formatMessageTime(time.Now()))

	inlineKeyboard := tu.InlineKeyboard(
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.refresh")).WithCallbackData(t.encodeQuery("tgid_refresh "+email)),
		),
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.removeTGUser")).WithCallbackData(t.encodeQuery("tgid_remove "+email)),
		),
	)

	if len(messageID) > 0 {
		t.editMessageTgBot(chatId, messageID[0], output, inlineKeyboard)
	} else {
		t.SendMsgToTgbot(chatId, output, inlineKeyboard)
		if t.userSelections == nil {
			return
		}
		requestID := int32(uuid.New().ID())
		t.userSelections[chatId] = telegramUserSelection{requestID: requestID, email: traffic.Email}
		requestUser := telego.KeyboardButtonRequestUsers{
			RequestID: requestID,
			UserIsBot: new(bool),
		}
		keyboard := tu.Keyboard(
			tu.KeyboardRow(
				tu.KeyboardButton(t.I18nBot("tgbot.buttons.selectTGUser")).WithRequestUsers(&requestUser),
			),
			tu.KeyboardRow(
				tu.KeyboardButton(t.I18nBot("tgbot.buttons.closeKeyboard")),
			),
		).WithIsPersistent().WithResizeKeyboard()
		t.SendMsgToTgbot(chatId, t.I18nBot("tgbot.buttons.selectOneTGUser"), keyboard)
	}
}

// searchClient searches for a client by email and sends the information.
func (t *Tgbot) searchClient(chatId int64, email string, messageID ...int) {
	traffic, err := t.telegramAccountTraffic(email)
	if err != nil {
		logger.Warning(err)
		msg := t.I18nBot("tgbot.wentWrong")
		t.SendMsgToTgbot(chatId, msg)
		return
	}
	if traffic == nil {
		msg := t.I18nBot("tgbot.noResult")
		t.SendMsgToTgbot(chatId, msg)
		return
	}

	output := t.clientInfoMsg(traffic, true, true, true, true, true, true)

	inlineKeyboard := t.telegramAdminClientKeyboard(email,
		tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.refresh")).WithCallbackData(t.encodeQuery("client_refresh "+email)))

	if len(messageID) > 0 {
		t.editMessageTgBot(chatId, messageID[0], output, inlineKeyboard)
	} else {
		t.SendMsgToTgbot(chatId, output, inlineKeyboard)
	}
}

func (t *Tgbot) telegramAdminClientKeyboard(email string, refresh telego.InlineKeyboardButton) *telego.InlineKeyboardMarkup {
	return tu.InlineKeyboard(
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton(t.I18nBot("pages.groups.title")).WithCallbackData(t.encodeQuery("client_groups "+email)),
			tu.InlineKeyboardButton(t.I18nBot("subscription.title")).WithCallbackData(t.encodeQuery("client_sub_links "+email)),
		),
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton(t.I18nBot("tgbot.connectionMenu")).WithCallbackData(t.encodeQuery("connection_inbounds "+email)),
		),
		tu.InlineKeyboardRow(
			refresh,
		),
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.resetTraffic")).WithCallbackData(t.encodeQuery("reset_traffic "+email)),
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.limitTraffic")).WithCallbackData(t.encodeQuery("limit_traffic "+email)),
		),
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.resetExpire")).WithCallbackData(t.encodeQuery("reset_exp "+email)),
		),
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.ipLog")).WithCallbackData(t.encodeQuery("ip_log "+email)),
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.ipLimit")).WithCallbackData(t.encodeQuery("ip_limit "+email)),
		),
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.setTGUser")).WithCallbackData(t.encodeQuery("tg_user "+email)),
		),
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.toggle")).WithCallbackData(t.encodeQuery("toggle_enable "+email)),
		),
	)
}

// getCommonClientButtons returns the shared inline keyboard rows for client configuration
func (t *Tgbot) getCommonClientButtons() [][]telego.InlineKeyboardButton {
	return [][]telego.InlineKeyboardButton{
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.limitTraffic")).WithCallbackData("add_client_ch_default_traffic"),
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.resetExpire")).WithCallbackData("add_client_ch_default_exp"),
		),
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.change_comment")).WithCallbackData("add_client_ch_default_comment"),
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.ipLimit")).WithCallbackData("add_client_ch_default_ip_limit"),
		),
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.submitDisable")).WithCallbackData("add_client_submit_disable"),
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.submitEnable")).WithCallbackData("add_client_submit_enable"),
		),
		tu.InlineKeyboardRow(
			tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.cancel")).WithCallbackData("add_client_cancel"),
		),
	}
}

// addClient handles the process of adding a new client to an inbound.
func (t *Tgbot) addClient(chatId int64, msg string, messageID ...int) {
	inbound, err := t.draftInbound()
	if err != nil {
		t.SendMsgToTgbot(chatId, err.Error())
		return
	}

	protocol := inbound.Protocol

	var protocolRows [][]telego.InlineKeyboardButton
	switch protocol {
	case model.VMESS, model.VLESS:
		protocolRows = [][]telego.InlineKeyboardButton{
			tu.InlineKeyboardRow(
				tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.change_email")).WithCallbackData("add_client_ch_default_email"),
				tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.change_id")).WithCallbackData("add_client_ch_default_id"),
			),
		}
	case model.Trojan:
		protocolRows = [][]telego.InlineKeyboardButton{
			tu.InlineKeyboardRow(
				tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.change_email")).WithCallbackData("add_client_ch_default_email"),
				tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.change_password")).WithCallbackData("add_client_ch_default_pass_tr"),
			),
		}
	case model.Shadowsocks:
		protocolRows = [][]telego.InlineKeyboardButton{
			tu.InlineKeyboardRow(
				tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.change_email")).WithCallbackData("add_client_ch_default_email"),
				tu.InlineKeyboardButton(t.I18nBot("tgbot.buttons.change_password")).WithCallbackData("add_client_ch_default_pass_sh"),
			),
		}
	}

	commonRows := t.getCommonClientButtons()
	inlineKeyboard := tu.InlineKeyboard(append(protocolRows, commonRows...)...)

	if len(messageID) > 0 {
		t.editMessageTgBot(chatId, messageID[0], msg, inlineKeyboard)
	} else {
		t.SendMsgToTgbot(chatId, msg, inlineKeyboard)
	}

}

// searchInbound searches for inbounds by remark and sends the results.
func (t *Tgbot) searchInbound(chatId int64, remark string) {
	inbounds, err := t.inboundService.SearchInbounds(remark)
	if err != nil {
		logger.Warning(err)
		msg := t.I18nBot("tgbot.wentWrong")
		t.SendMsgToTgbot(chatId, msg)
		return
	}
	if len(inbounds) == 0 {
		msg := t.I18nBot("tgbot.noInbounds")
		t.SendMsgToTgbot(chatId, msg)
		return
	}

	for _, inbound := range inbounds {
		info := ""
		info += t.I18nBot("tgbot.messages.inbound", "Remark=="+html.EscapeString(inbound.Remark))
		info += t.I18nBot("tgbot.messages.port", "Port=="+strconv.Itoa(inbound.Port))
		info += t.I18nBot("tgbot.messages.traffic", "Total=="+common.FormatTraffic((inbound.Up+inbound.Down)), "Upload=="+common.FormatTraffic(inbound.Up), "Download=="+common.FormatTraffic(inbound.Down))

		if inbound.ExpiryTime == 0 {
			info += t.I18nBot("tgbot.messages.expire", "Time=="+t.I18nBot("tgbot.unlimited"))
		} else {
			info += t.I18nBot("tgbot.messages.expire", "Time=="+t.formatMessageTime(time.Unix((inbound.ExpiryTime/1000), 0)))
		}
		t.SendMsgToTgbot(chatId, info)

		if len(inbound.ClientStats) > 0 {
			t.showTelegramClientList(chatId, 0, true, "inbound"+strconv.Itoa(inbound.Id), 0, 0)
		}
	}
}

// getExhausted retrieves and sends information about exhausted clients.
func (t *Tgbot) getExhausted(chatId int64) {
	warning := t.telegramWarningThresholds()
	accounts, err := t.telegramReportAccounts()
	if err != nil {
		logger.Warning(err)
		t.SendMsgToTgbot(chatId, t.I18nBot("tgbot.answers.errorOperation"))
		return
	}
	var exhaustedClients []xray.ClientTraffic
	disabledClients := 0
	for _, account := range accounts {
		if !account.traffic.Enable {
			disabledClients++
		} else if warning.near(account.traffic.ExpiryTime, account.traffic.Total, account.traffic.Up+account.traffic.Down) {
			exhaustedClients = append(exhaustedClients, account.traffic)
		}
	}
	var exhaustedInbounds []model.Inbound
	disabledInbounds := 0
	inbounds, err := t.inboundService.GetAllInbounds()
	if err != nil {
		logger.Warning(err)
		t.SendMsgToTgbot(chatId, t.I18nBot("tgbot.answers.errorOperation"))
		return
	}
	for _, inbound := range inbounds {
		if !inbound.Enable {
			disabledInbounds++
		} else if warning.near(inbound.ExpiryTime, inbound.Total, inbound.Up+inbound.Down) {
			exhaustedInbounds = append(exhaustedInbounds, *inbound)
		}
	}

	// Inbounds
	output := ""
	output += t.I18nBot("tgbot.messages.exhaustedCount", "Type=="+t.I18nBot("tgbot.inbounds"))
	output += t.I18nBot("tgbot.messages.disabled", "Disabled=="+strconv.Itoa(disabledInbounds))
	output += t.I18nBot("tgbot.messages.depleteSoon", "Deplete=="+strconv.Itoa(len(exhaustedInbounds)))

	if len(exhaustedInbounds) > 0 {
		output += t.I18nBot("tgbot.messages.depleteSoon", "Deplete=="+t.I18nBot("tgbot.inbounds"))

		for _, inbound := range exhaustedInbounds {
			output += t.I18nBot("tgbot.messages.inbound", "Remark=="+html.EscapeString(inbound.Remark))
			output += t.I18nBot("tgbot.messages.port", "Port=="+strconv.Itoa(inbound.Port))
			output += t.I18nBot("tgbot.messages.traffic", "Total=="+common.FormatTraffic((inbound.Up+inbound.Down)), "Upload=="+common.FormatTraffic(inbound.Up), "Download=="+common.FormatTraffic(inbound.Down))
			if inbound.ExpiryTime == 0 {
				output += t.I18nBot("tgbot.messages.expire", "Time=="+t.I18nBot("tgbot.unlimited"))
			} else {
				output += t.I18nBot("tgbot.messages.expire", "Time=="+t.formatMessageTime(time.Unix((inbound.ExpiryTime/1000), 0)))
			}
			output += "\r\n\r\n"
		}
	}

	// Clients
	exhaustedCC := len(exhaustedClients)
	output += t.I18nBot("tgbot.messages.exhaustedCount", "Type=="+t.I18nBot("tgbot.clients"))
	output += t.I18nBot("tgbot.messages.disabled", "Disabled=="+strconv.Itoa(disabledClients))
	output += t.I18nBot("tgbot.messages.depleteSoon", "Deplete=="+strconv.Itoa(exhaustedCC))

	output += t.I18nBot("tgbot.messages.refreshedOn", "Time=="+t.formatMessageTime(time.Now()))
	t.SendMsgToTgbot(chatId, output)
	if exhaustedCC > 0 {
		t.showTelegramClientList(chatId, 0, true, "report", 0, 0)
	}
}

// notifyExhausted sends one summary per Telegram identity, with one entry per account.
func (t *Tgbot) notifyExhausted() {
	accounts, err := t.telegramReportAccounts()
	if err != nil {
		logger.Warning(err)
		return
	}
	warning := t.telegramWarningThresholds()
	for chatID, report := range warning.recipients(accounts) {
		output := t.I18nBot("tgbot.messages.exhaustedCount", "Type=="+t.I18nBot("tgbot.clients"))
		output += t.I18nBot("tgbot.messages.disabled", "Disabled=="+strconv.Itoa(report.disabled))
		output += t.I18nBot("tgbot.messages.depleteSoon", "Deplete=="+strconv.Itoa(len(report.expiring)))
		for _, traffic := range report.expiring {
			output += t.clientInfoMsg(&traffic, false, false, false, true, true, false) + "\r\n\r\n"
		}
		t.SendMsgToTgbot(chatID, output)
	}
}

// onlineClients retrieves and sends information about online clients.
func (t *Tgbot) onlineClients(chatId int64, page, messageID int) {
	t.showTelegramClientList(chatId, 0, true, "online", page, messageID)
}

// sendBackup sends the same archive exported by the web panel.
func (t *Tgbot) sendBackup(chatID int64) {
	data, err := t.serverService.BuildPanelBackup()
	if err == nil {
		err = t.sendPanelBackup(chatID, data, t.telegramBackupReport(time.Now()))
	}
	if err != nil {
		logger.Error("Telegram panel backup:", err)
		t.SendMsgToTgbot(chatID, t.I18nBot("tgbot.answers.errorOperation"))
	}
}

func (t *Tgbot) sendPanelBackup(chatID int64, data []byte, messages []string) error {
	if len(data) == 0 {
		return errors.New("Telegram backup document is empty")
	}
	document := tu.Document(tu.ID(chatID), tu.FileFromBytes(data, "vpn-ui-backup.zip"))
	if len(messages) > 0 {
		document.Caption, document.ParseMode = messages[0], telego.ModeHTML
	}
	if err := telegramSendDocumentWithSize(document, int64(len(data))); err != nil {
		var rejected *telegoapi.Error
		if errors.As(err, &rejected) {
			if rejected.ErrorCode == http.StatusRequestEntityTooLarge {
				return errors.New("backup document exceeds the Telegram API server upload limit")
			}
			return fmt.Errorf("Telegram rejected the backup document (API code %d)", rejected.ErrorCode)
		}
		return errors.New("Telegram backup document delivery could not be confirmed")
	}
	for i := 1; i < len(messages); i++ {
		t.SendMsgToTgbot(chatID, messages[i])
	}
	return nil
}

func telegramSendDocument(document *telego.SendDocumentParams) error {
	return telegramSendDocumentWithSize(document, 0)
}

func telegramSendDocumentWithSize(document *telego.SendDocumentParams, size int64) error {
	tgBotMutex.Lock()
	client := bot
	tgBotMutex.Unlock()
	if client == nil {
		return errors.New("Telegram bot is unavailable")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	sent, err := client.SendDocument(ctx, document)
	if err != nil {
		return err
	}
	if size > 0 && (sent == nil || sent.Document == nil || sent.Document.FileID == "" ||
		(sent.Document.FileSize > 0 && sent.Document.FileSize != size)) {
		return errors.New("Telegram returned an invalid backup document confirmation")
	}
	return nil
}

// sendCallbackAnswerTgBot answers a callback query with a message.
func (t *Tgbot) sendCallbackAnswerTgBot(id string, message string) {
	params := telego.AnswerCallbackQueryParams{
		CallbackQueryID: id,
		Text:            message,
	}
	if err := bot.AnswerCallbackQuery(context.Background(), &params); err != nil {
		logger.Warning(err)
	}
}

// editMessageCallbackTgBot edits the reply markup of a message.
func (t *Tgbot) editMessageCallbackTgBot(chatId int64, messageID int, inlineKeyboard *telego.InlineKeyboardMarkup) {
	params := telego.EditMessageReplyMarkupParams{
		ChatID:      tu.ID(chatId),
		MessageID:   messageID,
		ReplyMarkup: t.withMainMenu(inlineKeyboard),
	}
	if _, err := bot.EditMessageReplyMarkup(context.Background(), &params); err != nil {
		logger.Warning(err)
	}
}

// editMessageTgBot edits the text and reply markup of a message.
func (t *Tgbot) editMessageTgBot(chatId int64, messageID int, text string, inlineKeyboard ...*telego.InlineKeyboardMarkup) {
	params := telego.EditMessageTextParams{
		ChatID:    tu.ID(chatId),
		MessageID: messageID,
		Text:      text,
		ParseMode: "HTML",
	}
	if len(inlineKeyboard) > 0 {
		params.ReplyMarkup = t.withMainMenu(inlineKeyboard[0])
	} else if t.userStates != nil {
		params.ReplyMarkup = t.withMainMenu(nil)
	}
	if _, err := bot.EditMessageText(context.Background(), &params); err != nil {
		logger.Warning(err)
	}
}

// SendMsgToTgbotDeleteAfter sends a message and deletes it after a specified delay.
func (t *Tgbot) SendMsgToTgbotDeleteAfter(chatId int64, msg string, delayInSeconds int, replyMarkup ...telego.ReplyMarkup) {
	// Determine if replyMarkup was passed; otherwise, set it to nil
	var replyMarkupParam telego.ReplyMarkup
	if len(replyMarkup) > 0 {
		replyMarkupParam = replyMarkup[0] // Use the first element
	}

	// Send the message
	sentMsg, err := bot.SendMessage(context.Background(), &telego.SendMessageParams{
		ChatID:      tu.ID(chatId),
		Text:        msg,
		ReplyMarkup: replyMarkupParam, // Use the correct replyMarkup value
	})
	if err != nil {
		logger.Warning("Failed to send message:", err)
		return
	}

	// Delete the sent message after the specified number of seconds
	go func() {
		time.Sleep(time.Duration(delayInSeconds) * time.Second) // Wait for the specified delay
		t.deleteMessageTgBot(chatId, sentMsg.MessageID)         // Delete the message
	}()
}

// deleteMessageTgBot deletes a message from the chat.
func (t *Tgbot) deleteMessageTgBot(chatId int64, messageID int) {
	params := telego.DeleteMessageParams{
		ChatID:    tu.ID(chatId),
		MessageID: messageID,
	}
	if err := bot.DeleteMessage(context.Background(), &params); err != nil {
		logger.Warning("Failed to delete message:", err)
	} else {
		logger.Info("Message deleted successfully")
	}
}

// isSingleWord checks if the text contains only a single word.
func (t *Tgbot) isSingleWord(text string) bool {
	text = strings.TrimSpace(text)
	re := regexp.MustCompile(`\s+`)
	return re.MatchString(text)
}
