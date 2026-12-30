package service

import (
	"cmp"
	"encoding/json"
	"math/bits"
	"sort"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/xray"
	"gorm.io/gorm"
)

// The account-centric view behind the Clients page.
//
// Everything else in the panel is organised by INBOUND: an account is found by
// opening the inbound that serves it. That made sense while an account lived on
// exactly one, and stopped making sense the moment one account could be on
// several, because there was then no page that showed the account itself.
//
// This is a read model and nothing more. Every mutation the page performs goes
// back through the existing addClient / updateClient / delClientByEmail /
// bulkUpdateClients routes with an inboundIds set, so there is ONE write path for
// clients and not two to keep in step.

// AccountMembershipView is one inbound an account is served on, named the way an
// operator recognises it rather than by id alone.
type AccountMembershipView struct {
	DeviceLimitSupported bool   `json:"deviceLimitSupported"`
	IPLimitSupported     bool   `json:"ipLimitSupported"`
	NodeID               int    `json:"nodeId"`
	NodeName             string `json:"nodeName,omitempty"`
	InboundId            int    `json:"inboundId"`
	Protocol             string `json:"protocol"`
	Remark               string `json:"remark"`
	Port                 int    `json:"port"`
	Enable               bool   `json:"enable"`
	Slot                 *int   `json:"slot"`
	// Method is the shadowsocks cipher, and empty for every other protocol. It is
	// reported because a 2022-blake3 cipher refuses a user password that is not
	// base64 of its exact key length, so a form offering ONE password for an
	// account spanning several protocols has to generate it in the strict shape
	// whenever one of these is in the set. Every other protocol takes any string,
	// so the strict shape satisfies all of them at once.
	Method string `json:"method,omitempty"`
	// ClientId is the value THIS protocol addresses the account by, which is the
	// path parameter /updateClient/:clientId and /delClient/:clientId take.
	//
	// It is protocol-dependent (a uuid for vmess and vless, the password for
	// trojan and the credential VPNs, the auth for hysteria, the email only for
	// shadowsocks), so a caller cannot derive it from the email. Without it the
	// Clients page sent the email and every edit came back "empty client ID" for
	// all but one protocol.
	ClientId string `json:"clientId"`
}

// AccountCredentials is the account's own credential columns, reported ONLY for an
// account no inbound serves.
//
// Every other row leaves them out and the page reads them off the stored client
// entries instead (see loadCredentialsFrom in modals/client_membership_modal.html),
// because those entries are what the daemon actually authenticates and the two can
// legitimately differ - a 2022-blake3 membership holds a PSK minted for itself
// alone. An account on no inbound has no stored entry anywhere, so the columns are
// the only copy there is, and without them the edit form opens with every credential
// box blank. That is not cosmetic: ticking an inbound then mints a fresh credential
// for a field that only LOOKED empty, and every config the customer already
// installed stops authenticating.
//
// No new exposure. The same page already loads every inbound's settings blob to
// render the credentials in its expander, so this is the same data for the one kind
// of account that is in no blob.
type AccountCredentials struct {
	UUID        string `json:"uuid,omitempty"`
	Password    string `json:"password,omitempty"`
	VpnUsername string `json:"vpnUsername,omitempty"`
	Auth        string `json:"auth,omitempty"`
	Secret      string `json:"secret,omitempty"`
	NaiveUser   string `json:"naiveUsername,omitempty"`
	Security    string `json:"security,omitempty"`
}

// AccountRow is one line of the Clients table.
type AccountRow struct {
	GroupIDs          []int        `json:"groupIds"`
	OwnerID           int          `json:"ownerId"`
	OwnerUsername     string       `json:"ownerUsername"`
	OwnerIsFallback   bool         `json:"ownerIsFallback,omitempty"`
	Id                int          `json:"id"`
	Email             string       `json:"email"`
	Enable            bool         `json:"enable"`
	SubID             string       `json:"subId"`
	LegacySubID       string       `json:"legacySubId,omitempty"`
	Comment           string       `json:"comment"`
	TotalGB           int64        `json:"totalGB"`    // bytes, despite the name
	ExpiryTime        int64        `json:"expiryTime"` // ms; negative = delayed start
	RenewalDuration   int64        `json:"renewalDuration"`
	CreatedAt         int64        `json:"createdAt"`
	LastRenewedAt     int64        `json:"lastRenewedAt"`
	AutoRenew         bool         `json:"autoRenew"`
	AutoRenewLimit    int          `json:"autoRenewLimit"`
	AutoRenewCount    int          `json:"autoRenewCount"`
	AutoRenewQuota      *int64       `json:"autoRenewQuota"`
	AutoRenewDuration   *int64       `json:"autoRenewDuration"`
	UnpaidCutoffEnabled bool         `json:"unpaidCutoffEnabled"`
	UnpaidCutoffGB      float64      `json:"unpaidCutoffGB"`
	LastOnline        int64        `json:"lastOnline"`
	OnlineSince       int64        `json:"onlineSince"`
	LiveRate          *AccountRate `json:"liveRate,omitempty"`
	Reset             int          `json:"reset"`
	LimitIP           int          `json:"limitIp"`
	// TgID is the Telegram chat the bot notifies. Reported so the Clients form can
	// edit it without a second read; 0 means the account is not linked.
	TgID int64 `json:"tgId"`
	// The three per-account limit OVERRIDES, reported so the client form can show
	// what is actually set without a second read.
	//
	// Pointers all the way out to the browser, and NOT omitempty. The form has to
	// tell "this account overrides the inbound with 0, meaning unlimited" from "this
	// account inherits whatever the inbound says", and those are the same value once
	// a nil becomes a 0. omitempty would collapse an explicit 0 into an absent key
	// and lose exactly that distinction; null on the wire is what the empty box in
	// the Limits tab reads back as.
	//
	// LimitIP above is the IP-limit override and is deliberately NOT one of these: it
	// is a plain int that predates the feature, where 0 already means "inherit" (see
	// resolveIPLimit).
	FairUse           *model.FairUsePolicy    `json:"fairUse"`
	SpeedLimitDown    *float64                `json:"speedLimitDown"`
	SpeedLimitUp      *float64                `json:"speedLimitUp"`
	UserLimitOverride *int                    `json:"userLimitOverride"`
	WgConfigCount     *int                    `json:"wgConfigCount"`
	AwgConfigCount    *int                    `json:"awgConfigCount"`
	GreConfigCount    *int                    `json:"greConfigCount"`
	Up                int64                   `json:"up"`
	Down              int64                   `json:"down"`
	Memberships       []AccountMembershipView `json:"memberships"`
	// Credentials is set only when Memberships is empty. See AccountCredentials.
	Credentials *AccountCredentials `json:"credentials,omitempty"`
	// OwnedByReseller is the reseller's user id, or 0 for a house account. Shown
	// only to whoever may already see resellers.
	OwnedByReseller int `json:"ownedByReseller"`
}

// AccountListResult is one page of the Clients table.
type AccountListResult struct {
	CanTransferOwnership bool         `json:"canTransferOwnership"`
	Rows                 []AccountRow `json:"rows"`
	Online               int          `json:"online"`
	Enabled              int          `json:"enabled"`
	Disabled             int          `json:"disabled"`
	Total                int          `json:"total"` // rows matching the search, before paging
	Page                 int          `json:"page"`
	Size                 int          `json:"size"`
	// Sort echoes back the ordering that was actually applied, normalised. The menu
	// ticks its selected item from THIS rather than from what it asked for, so a key
	// the server does not know falls back visibly instead of leaving the menu
	// pointing at an ordering the list is not in.
	Sort string `json:"sort"`
}

// Sort keys identify a complete order and are shared by the menu and column headers.
const (
	AccountSortTraffic         = "traffic"
	AccountSortDays            = "days"
	AccountSortName            = "name"
	AccountSortNewest          = "newest"
	AccountSortOldest          = "oldest"
	AccountSortOnline          = "online"
	AccountSortEnabled         = "enable"
	AccountSortDisabled        = "disable"
	AccountSortNameReverse     = "name-desc"
	AccountSortTrafficLow      = "traffic-low"
	AccountSortDaysLongest     = "days-longest"
	AccountSortOffline         = "offline"
	AccountSortOwner           = "owner"
	AccountSortOwnerReverse    = "owner-desc"
	AccountSortInbounds        = "inbounds"
	AccountSortInboundsReverse = "inbounds-desc"
	AccountSortAutoRenewAsc    = "auto-renew-asc"
	AccountSortAutoRenewDesc   = "auto-renew-desc"
)

// ListAccounts returns the accounts the caller may see, filtered and paged.
//
// SCOPING IS THE WHOLE SECURITY SURFACE OF THIS ENDPOINT, and it fails closed.
// The underlying tables are panel-wide, so an unscoped list would hand every
// admin every other admin's customers and every reseller every other seller's:
//
//   - a super admin sees everything;
//   - a reseller sees ONLY the accounts they own (the ledger's OwnedEmails), which
//     is narrower than their inbound grants, because a shared inbound carries
//     other sellers' customers too;
//   - an ordinary admin sees accounts with at least one membership on an inbound
//     they hold, which is exactly what the Inbounds page already shows them.
func (s *AccountService) ListAccounts(user *model.User, page, size int, search, sortKey string) (*AccountListResult, error) {
	return s.listAccounts(user, page, size, search, sortKey, false, "", false)
}

func (s *AccountService) ListExpiredOwnedAccounts(user *model.User, page, size int, search, sortKey string) (*AccountListResult, error) {
	return s.listAccounts(user, page, size, search, sortKey, true, "", false)
}

func (s *AccountService) ListAccountUpdates(user *model.User, page, size int, search, sortKey string, expiredOwned bool) (*AccountListResult, error) {
	return s.listAccounts(user, page, size, search, sortKey, expiredOwned, "", true)
}

func (s *AccountService) AccountForEdit(user *model.User, email string) (*AccountRow, error) {
	if accountKey(email) == "" {
		return nil, gorm.ErrRecordNotFound
	}
	result, err := s.listAccounts(user, 1, 1, "", "", false, accountKey(email), false)
	if err != nil {
		return nil, err
	}
	if len(result.Rows) != 1 {
		return nil, gorm.ErrRecordNotFound
	}
	return &result.Rows[0], nil
}

func (s *AccountService) listAccounts(user *model.User, page, size int, search, sortKey string, expiredOwned bool, email string, liveOnly bool) (*AccountListResult, error) {
	if user == nil {
		// No identity, no rows. Never an unscoped list.
		return &AccountListResult{Rows: []AccountRow{}, Sort: AccountSortNewest}, nil
	}
	if page < 1 {
		page = 1
	}
	if size < 1 || size > 500 {
		size = 50
	}

	db := database.GetDB()

	var accounts []model.Account
	query := db.Order("email ASC")
	if email != "" {
		query = query.Where("LOWER(TRIM(email)) = ?", email)
	}
	if err := query.Find(&accounts).Error; err != nil {
		return nil, err
	}

	memberships, err := s.membershipViews()
	if err != nil {
		return nil, err
	}

	visible, err := s.visibilityFilter(user)
	if err != nil {
		return nil, err
	}

	// Filter by caller visibility and search before loading the account-side
	// projections. The previous implementation scanned every traffic row,
	// reseller ownership row and group link even for a one-account search.
	needle := strings.ToLower(strings.TrimSpace(search))
	candidates := make([]model.Account, 0, len(accounts))
	candidateKeys := make([]string, 0, len(accounts))
	candidateIDs := make([]int, 0, len(accounts))
	for i := range accounts {
		account := &accounts[i]
		mine := memberships[account.Id]
		if !(expiredOwned && user.IsPanelOwner) && !visible(account, mine) {
			continue
		}
		if needle != "" && !accountMatches(account, mine, needle) {
			continue
		}
		candidates = append(candidates, *account)
		candidateKeys = append(candidateKeys, accountKey(account.Email))
		candidateIDs = append(candidateIDs, account.Id)
	}

	usage := map[string]*xray.ClientTraffic{}
	if len(candidateKeys) > 0 {
		var traffics []xray.ClientTraffic
		if err := db.Where("LOWER(TRIM(email)) IN ?", candidateKeys).Find(&traffics).Error; err != nil {
			return nil, err
		}
		for i := range traffics {
			usage[accountKey(traffics[i].Email)] = &traffics[i]
		}
	}

	owner := map[string]int{}
	if len(candidateKeys) > 0 {
		var ledger []model.ResellerClient
		if err := db.Where("LOWER(TRIM(email)) IN ?", candidateKeys).Order("id").Find(&ledger).Error; err != nil {
			return nil, err
		}
		for _, rc := range ledger {
			owner[accountKey(rc.Email)] = rc.UserId
		}
	}

	var admins []model.User
	if err := db.Select("id,username,is_super_admin,is_panel_owner").Order("id").Find(&admins).Error; err != nil {
		return nil, err
	}
	names := map[int]string{}
	rootID, firstSuperID := 0, 0
	for _, admin := range admins {
		names[admin.Id] = admin.Username
		if admin.IsPanelOwner && rootID == 0 {
			rootID = admin.Id
		}
		if admin.IsSuperAdmin && firstSuperID == 0 {
			firstSuperID = admin.Id
		}
	}
	if rootID == 0 {
		rootID = firstSuperID
	}
	rows := make([]AccountRow, 0, len(candidates))
	groupIDs := map[int][]int{}
	if len(candidateIDs) > 0 {
		var groupLinks []model.AccountGroup
		if err := db.Where("account_id IN ?", candidateIDs).Order("group_id").Find(&groupLinks).Error; err != nil {
			return nil, err
		}
		for _, link := range groupLinks {
			groupIDs[link.AccountID] = append(groupIDs[link.AccountID], link.GroupID)
		}
	}
	createdAt := make(map[int]int64, len(candidates))
	now := time.Now().UnixMilli()
	for i := range candidates {
		account := &candidates[i]
		key := accountKey(account.Email)
		mine := memberships[account.Id]
		row := AccountRow{
			Id: account.Id, Email: account.Email, Enable: account.Enable,
			SubID: account.SubID, Comment: account.Comment,
			TotalGB: account.TotalGB, ExpiryTime: account.ExpiryTime,
			RenewalDuration: account.RenewalDuration, CreatedAt: account.CreatedAt,
			LastRenewedAt: account.LastRenewedAt, AutoRenew: account.AutoRenew,
			AutoRenewLimit: account.AutoRenewLimit, AutoRenewCount: account.AutoRenewCount,
			AutoRenewQuota: account.AutoRenewQuota, AutoRenewDuration: account.AutoRenewDuration,
			UnpaidCutoffEnabled: account.UnpaidCutoffEnabled, UnpaidCutoffGB: account.UnpaidCutoffGB,
			Reset: account.Reset, LimitIP: account.LimitIP, TgID: account.TgID,
			FairUse: account.FairUse, SpeedLimitDown: account.SpeedLimitDown, SpeedLimitUp: account.SpeedLimitUp,
			UserLimitOverride: account.UserLimitOverride,
			WgConfigCount:     account.WgConfigCount,
			AwgConfigCount:    account.AwgConfigCount,
			GreConfigCount:    account.GreConfigCount,
			Memberships:       mine, OwnedByReseller: owner[key],
		}
		row.GroupIDs = append([]int{}, groupIDs[account.Id]...)
		row.OwnerID = owner[key]
		if row.OwnerID == 0 && (account.OwnerConfirmed || account.OwnerAdminID != rootID) {
			row.OwnerID = account.OwnerAdminID
		}
		if row.OwnerID == 0 && !account.OwnerConfirmed {
			row.OwnerID = account.InferredOwnerID
		}
		if row.OwnerID == 0 {
			row.OwnerID = rootID
			row.OwnerIsFallback = rootID > 0
		}
		row.OwnerUsername = names[row.OwnerID]
		if len(mine) == 0 {
			// Nothing serves it, so no settings blob carries its credentials and this
			// row is the only place the edit form can read them from.
			row.Credentials = &AccountCredentials{
				UUID: account.UUID, Password: account.Password,
				VpnUsername: account.VpnUsername, Auth: account.Auth,
				Secret: account.Secret, NaiveUser: account.NaiveUser,
				Security: account.Security,
			}
		}
		// client_traffics is one row per account panel-wide, and it is what the
		// enforcement paths actually read, so it wins over the account row for the
		// three fields both carry.
		//
		// Not belt-and-braces: several paths write settings.clients and
		// client_traffics without going through the accounts layer at all, the
		// depletion sweep in disableInvalidClients most of all. Reading enable off
		// the account row showed a depleted account as still on, days after the
		// data plane had cut it off.
		if t := usage[key]; t != nil {
			row.Up, row.Down, row.LastOnline = t.Up, t.Down, t.LastOnline
			row.Enable = t.Enable
			row.TotalGB = t.Total
			row.ExpiryTime = t.ExpiryTime
		}
		if expiredOwned && ((!user.IsPanelOwner && row.OwnerID != user.Id) || !renewalDepleted(&xray.ClientTraffic{
			ExpiryTime: row.ExpiryTime, Total: row.TotalGB, Up: row.Up, Down: row.Down,
		}, now)) {
			continue
		}
		createdAt[account.Id] = account.CreatedAt
		rows = append(rows, row)
	}

	// Ordered BEFORE paging, which is the whole reason this is server-side. The
	// page only ever holds one slice of the list, so sorting in the browser would
	// order fifty rows out of two hundred and call it a sort.
	// The online snapshot also supplies the connected count for the filtered list.
	var inboundService InboundService
	online := make(map[string]bool)
	for _, email := range inboundService.GetOnlineClients() {
		online[accountKey(email)] = true
	}
	firstSeen := accountOnlineStart.snapshot()
	for i := range rows {
		rows[i].OnlineSince = firstSeen[accountKey(rows[i].Email)]
	}
	sortKey = sortAccountRows(rows, createdAt, online, sortKey)

	enabled, connected := 0, 0
	for _, row := range rows {
		if row.Enable {
			enabled++
		}
		if online[accountKey(row.Email)] {
			connected++
		}
	}
	total := len(rows)
	start := (page - 1) * size
	if start > total {
		start = total
	}
	end := start + size
	if end > total {
		end = total
	}
	rates := CurrentAccountRates()
	for i := start; i < end; i++ {
		key := accountKey(rows[i].Email)
		if rate, ok := rates[key]; ok && online[key] {
			rows[i].LiveRate = &rate
		}
	}
	if liveOnly {
		for i := start; i < end; i++ {
			row := rows[i]
			rows[i] = AccountRow{
				Id: row.Id, Email: row.Email, Enable: row.Enable, Up: row.Up, Down: row.Down,
				TotalGB: row.TotalGB, ExpiryTime: row.ExpiryTime, RenewalDuration: row.RenewalDuration,
				LastRenewedAt: row.LastRenewedAt, AutoRenew: row.AutoRenew, AutoRenewCount: row.AutoRenewCount,
				AutoRenewLimit: row.AutoRenewLimit, AutoRenewQuota: row.AutoRenewQuota,
				AutoRenewDuration: row.AutoRenewDuration, LiveRate: row.LiveRate,
				UnpaidCutoffEnabled: row.UnpaidCutoffEnabled, UnpaidCutoffGB: row.UnpaidCutoffGB,
			}
		}
	} else {
		if err := attachAccountMembershipIdentities(db, rows[start:end]); err != nil {
			return nil, err
		}
		if err := attachImportedSubscriptionTokens(db, rows[start:end]); err != nil {
			return nil, err
		}
	}
	return &AccountListResult{
		Rows: rows[start:end], Total: total, Page: page, Size: size,
		Online: connected, Enabled: enabled, Disabled: total - enabled,
		Sort: sortKey, CanTransferOwnership: user.IsSuperAdmin,
	}, nil
}

// sortAccountRows orders the whole filtered list in place and returns the ordering
// it actually applied, which is what the caller echoes back.
//
// An unknown or empty key falls back to "newest" rather than erroring. A sort is a
// view preference, and refusing the request would leave an operator with an error
// toast instead of a list; the echoed key is how the menu learns which item to tick.
//
// EVERY comparison falls through to a unique tie-break, and that is load-bearing
// rather than tidy. Paging is applied to this slice immediately afterwards, so with
// an unstable order two accounts comparing equal could swap between the request for
// page 1 and the request for page 2, and the operator would see one of them twice
// and the other not at all. The three status orderings tie-break on email because
// that is the useful reading inside a group; the two age orderings tie-break on id,
// which is monotonic, so accounts created in the same millisecond still come back in
// the order they were made.
func sortAccountRows(rows []AccountRow, createdAt map[int]int64, online map[string]bool, sortKey string) string {
	switch sortKey {
	case AccountSortName, AccountSortNameReverse, AccountSortNewest, AccountSortOldest,
		AccountSortOnline, AccountSortOffline, AccountSortEnabled, AccountSortDisabled,
		AccountSortTraffic, AccountSortTrafficLow, AccountSortDays, AccountSortDaysLongest,
		AccountSortOwner, AccountSortOwnerReverse, AccountSortInbounds, AccountSortInboundsReverse,
		AccountSortAutoRenewAsc, AccountSortAutoRenewDesc:
	default:
		sortKey = AccountSortNewest
	}
	now := time.Now().UnixMilli()
	remaining := func(expiry int64) int64 {
		if expiry < 0 {
			return -max(expiry, -1<<63+1)
		}
		return expiry - now
	}
	usage := func(row *AccountRow) uint64 {
		return uint64(max(row.Up, 0)) + uint64(max(row.Down, 0))
	}
	sort.Slice(rows, func(i, j int) bool {
		a, b := &rows[i], &rows[j]
		ae, be := accountKey(a.Email), accountKey(b.Email)
		order := 0
		switch sortKey {
		case AccountSortTraffic, AccountSortTrafficLow:
			if (a.TotalGB > 0) != (b.TotalGB > 0) {
				return a.TotalGB > 0
			}
			if a.TotalGB > 0 {
				ua, ub := min(usage(a), uint64(a.TotalGB)), min(usage(b), uint64(b.TotalGB))
				ah, al := bits.Mul64(ua, uint64(b.TotalGB))
				bh, bl := bits.Mul64(ub, uint64(a.TotalGB))
				order = cmp.Compare(bh, ah)
				if order == 0 {
					order = cmp.Compare(bl, al)
				}
				if sortKey == AccountSortTrafficLow {
					order = -order
				}
			}
		case AccountSortDays, AccountSortDaysLongest:
			if (a.ExpiryTime == 0) != (b.ExpiryTime == 0) {
				return a.ExpiryTime != 0
			}
			order = cmp.Compare(remaining(a.ExpiryTime), remaining(b.ExpiryTime))
			if sortKey == AccountSortDaysLongest {
				order = -order
			}
		case AccountSortNameReverse:
			order = cmp.Compare(be, ae)
		case AccountSortOldest, AccountSortNewest:
			order = cmp.Or(cmp.Compare(createdAt[a.Id], createdAt[b.Id]), cmp.Compare(a.Id, b.Id))
			if sortKey == AccountSortNewest {
				order = -order
			}
		case AccountSortOnline, AccountSortOffline:
			ao, bo := online[ae], online[be]
			if ao != bo {
				return ao == (sortKey == AccountSortOnline)
			}
			at, bt := a.LastOnline, b.LastOnline
			if ao {
				at, bt = a.OnlineSince, b.OnlineSince
			}
			if (at == 0) != (bt == 0) {
				return at != 0
			}
			order = cmp.Compare(bt, at)
			if ao {
				order = -order
			} // Earliest observed connection has been online longest.
			if sortKey == AccountSortOffline {
				order = -order
			}
		case AccountSortEnabled, AccountSortDisabled:
			if a.Enable != b.Enable {
				return a.Enable == (sortKey == AccountSortEnabled)
			}
		case AccountSortOwner, AccountSortOwnerReverse:
			order = cmp.Compare(accountKey(a.OwnerUsername), accountKey(b.OwnerUsername))
			if sortKey == AccountSortOwnerReverse {
				order = -order
			}
		case AccountSortInbounds, AccountSortInboundsReverse:
			order = cmp.Compare(len(a.Memberships), len(b.Memberships))
			if sortKey == AccountSortInboundsReverse {
				order = -order
			}
		case AccountSortAutoRenewAsc, AccountSortAutoRenewDesc:
			if a.AutoRenew != b.AutoRenew {
				return a.AutoRenew == (sortKey == AccountSortAutoRenewDesc)
			}
			order = cmp.Compare(a.remainingRenewalsForSort(), b.remainingRenewalsForSort())
			if sortKey == AccountSortAutoRenewDesc {
				order = -order
			}
		}
		return cmp.Or(order, cmp.Compare(ae, be), cmp.Compare(a.Id, b.Id)) < 0
	})
	return sortKey
}

func (row AccountRow) remainingRenewalsForSort() int {
	if row.AutoRenew && row.AutoRenewLimit == 0 {
		return MaxAutoRenewLimit + 1
	}
	return max(0, row.AutoRenewLimit-row.AutoRenewCount)
}

// membershipViews maps every account id to the inbounds serving it, named.
func (s *AccountService) membershipViews() (map[int][]AccountMembershipView, error) {
	db := database.GetDB()

	var inbounds []model.Inbound
	if err := db.Model(&model.Inbound{}).
		Select("id", "node_id", "protocol", "remark", "port", "enable").Find(&inbounds).Error; err != nil {
		return nil, err
	}
	ptrs := []*model.Inbound{}
	for i := range inbounds {
		ptrs = append(ptrs, &inbounds[i])
	}
	if err := attachNodeAddresses(db, ptrs); err != nil {
		return nil, err
	}
	byId := make(map[int]*model.Inbound, len(inbounds))
	for i := range inbounds {
		byId[inbounds[i].Id] = &inbounds[i]
	}

	var rows []model.AccountInbound
	if err := db.Select("account_id", "inbound_id", "slot").Order("inbound_id ASC").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make(map[int][]AccountMembershipView, len(rows))
	for i := range rows {
		m := &rows[i]
		inbound, ok := byId[m.InboundId]
		if !ok {
			// A membership whose inbound is gone. Skipped rather than shown as a
			// blank row: nothing serves it, so it is not somewhere the account is.
			continue
		}
		view := AccountMembershipView{
			DeviceLimitSupported: userLimitOverrideApplies(inbound), IPLimitSupported: ipLimitEnforcedInCore(inbound),
			InboundId: inbound.Id, Protocol: string(inbound.Protocol),
			Remark: inbound.Remark, Port: inbound.Port, Enable: inbound.Enable, NodeID: inbound.NodeID, NodeName: inbound.NodeName,
			Slot: m.Slot,
		}
		out[m.AccountId] = append(out[m.AccountId], view)
	}
	return out, nil
}

// A protocol identity is only needed for accounts that will be returned to
// the caller. Sorting and visibility use the lightweight membership records.
func attachAccountMembershipIdentities(db *gorm.DB, rows []AccountRow) error {
	byInbound := make(map[int]map[string][]*AccountMembershipView)
	for i := range rows {
		row := &rows[i]
		key := accountKey(row.Email)
		for j := range row.Memberships {
			member := &row.Memberships[j]
			if byInbound[member.InboundId] == nil {
				byInbound[member.InboundId] = make(map[string][]*AccountMembershipView)
			}
			selected := byInbound[member.InboundId]
			selected[key] = append(selected[key], member)
		}
	}
	if len(byInbound) == 0 {
		return nil
	}
	ids := make([]int, 0, len(byInbound))
	for id := range byInbound {
		ids = append(ids, id)
	}
	var inbounds []model.Inbound
	if err := db.Select("id", "protocol", "settings").Where("id IN ?", ids).Find(&inbounds).Error; err != nil {
		return err
	}
	for _, inbound := range inbounds {
		selected := byInbound[inbound.Id]
		entries, ok := parseSettingsClients(inbound.Settings)
		if !ok {
			continue
		}
		identityField := clientIdentityKey(inbound.Protocol)
		for _, entry := range entries {
			email, _ := entry["email"].(string)
			if identity, ok := entry[identityField].(string); ok {
				for _, membership := range selected[accountKey(email)] {
					membership.ClientId = identity
				}
			}
		}
	}
	return nil
}

// visibilityFilter returns the predicate deciding whether one account is the
// caller's to see. Built once per request rather than per row.
func (s *AccountService) visibilityFilter(user *model.User) (func(*model.Account, []AccountMembershipView) bool, error) {
	if user.IsSuperAdmin {
		return func(*model.Account, []AccountMembershipView) bool { return true }, nil
	}

	if user.IsReseller {
		// Narrower than their inbound grants on purpose: a reseller is legitimately
		// given a SHARED inbound, and that inbound carries other sellers' customers.
		// Scoping by grant would show them those.
		var resellerService ResellerService
		owned, err := resellerService.OwnedEmails(user.Id)
		if err != nil {
			return nil, err
		}
		// A panel-confirmed legacy assignment is enough for the client list
		// and history. Quota purchases and refunds still use the billing ledger.
		var confirmed []string
		if err := database.GetDB().Table("accounts a").
			Where("(a.owner_confirmed OR a.inferred_owner_id>0) AND "+database.ActivityOwnerSQL+"=?", user.Id).
			Pluck("a.email", &confirmed).Error; err != nil {
			return nil, err
		}
		for _, email := range confirmed {
			owned[accountKey(email)] = true
		}
		return func(a *model.Account, _ []AccountMembershipView) bool {
			return owned[accountKey(a.Email)]
		}, nil
	}

	var adminService AdminService
	ids, err := adminService.AccessibleInboundIds(user.Id)
	if err != nil {
		return nil, err
	}
	granted := make(map[int]bool, len(ids))
	for _, id := range ids {
		granted[id] = true
	}
	return func(_ *model.Account, memberships []AccountMembershipView) bool {
		for _, m := range memberships {
			if granted[m.InboundId] {
				return true
			}
		}
		return false
	}, nil
}

// accountMatches is the search predicate: email, comment, subId, or the name of
// any inbound it is served on.
func accountMatches(account *model.Account, memberships []AccountMembershipView, needle string) bool {
	if strings.Contains(strings.ToLower(account.Email), needle) ||
		strings.Contains(strings.ToLower(account.Comment), needle) ||
		strings.Contains(strings.ToLower(account.SubID), needle) {
		return true
	}
	for _, m := range memberships {
		if strings.Contains(strings.ToLower(m.Remark), needle) ||
			strings.Contains(strings.ToLower(m.Protocol), needle) {
			return true
		}
	}
	return false
}

// AssignableInboundsFor returns the inbounds the caller may put an account on,
// for the page's inbound picker. Same grant the write path enforces, so the
// picker cannot offer something the save would then refuse.
// settingsHoldClients reports whether an inbound's settings carry a clients array
// at all. dokodemo-door, socks, http and single-user shadowsocks legitimately do
// not, and parseSettingsClients cannot answer this: it returns ok=true for them,
// because "no clients array" and "unparseable" have to stay distinguishable there
// (treating the first as the second would delete every membership).
// inboundMethod reads settings.method, which only shadowsocks carries.
func inboundMethod(settings string) string {
	var root map[string]json.RawMessage
	if err := json.Unmarshal([]byte(settings), &root); err != nil || root == nil {
		return ""
	}
	var method string
	_ = json.Unmarshal(root["method"], &method)
	return method
}

func settingsHoldClients(protocol model.Protocol, settings string) bool {
	// The Xray-native wireguard inbound stores `peers`, not `clients`, so on this
	// test alone it looked like an inbound nothing could be a member of: the picker
	// never offered it, and an operator could create one and then had no way at all
	// to put an account on it. It holds clients now (see web/service/wgxray.go); the
	// array is created by the reconcile, so answer for the protocol rather than
	// waiting for the first reconcile to make the inbound assignable.
	if protocol == model.WireGuard {
		return true
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal([]byte(settings), &root); err != nil || root == nil {
		return false
	}
	clients := root["clients"]
	return len(clients) != 0 && clients[0] == '['
}

func (s *AccountService) AssignableInboundsFor(user *model.User) ([]AccountMembershipView, error) {
	return s.assignableInboundsFor(database.GetDB(), user)
}

func (s *AccountService) assignableInboundsFor(db *gorm.DB, user *model.User) ([]AccountMembershipView, error) {
	if user == nil {
		return nil, nil
	}
	var inbounds []model.Inbound
	if err := db.Model(&model.Inbound{}).
		Select("id", "protocol", "remark", "port", "enable", "settings").
		Order("id ASC").Find(&inbounds).Error; err != nil {
		return nil, err
	}

	allowed := func(int) bool { return true }
	if !user.IsSuperAdmin {
		var ids []int
		if err := effectiveInboundAccess(db).Where("user_id = ?", user.Id).Pluck("inbound_id", &ids).Error; err != nil {
			return nil, err
		}
		granted := make(map[int]bool, len(ids))
		for _, id := range ids {
			granted[id] = true
		}
		allowed = func(id int) bool { return granted[id] }
	}

	out := make([]AccountMembershipView, 0, len(inbounds))
	for i := range inbounds {
		in := &inbounds[i]
		if !allowed(in.Id) {
			continue
		}
		// An inbound with no client list has nothing to be a member OF, and
		// offering it only produces a save the server refuses. Same rule the
		// client form's own checklist applies (modals/client_modal.html).
		if !settingsHoldClients(in.Protocol, in.Settings) {
			continue
		}
		method := ""
		if in.Protocol == model.Shadowsocks {
			method = inboundMethod(in.Settings)
		}
		out = append(out, AccountMembershipView{
			DeviceLimitSupported: userLimitOverrideApplies(in), IPLimitSupported: ipLimitEnforcedInCore(in),
			InboundId: in.Id, Protocol: string(in.Protocol),
			Remark: in.Remark, Port: in.Port, Enable: in.Enable,
			Method: method,
		})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].InboundId < out[j].InboundId })
	return out, nil
}
