package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mhsanaei/3x-ui/v2/config"
	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
	"github.com/mhsanaei/3x-ui/v2/logger"
	"github.com/mhsanaei/3x-ui/v2/xray"
	"github.com/oschwald/maxminddb-golang"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const clientActivityRetention = 30 * 24 * time.Hour
const clientActivityBatchLimit = 4096

// Owners can manage any account; a delegated grant applies to the operator's own customers.
func CanUseClientActivity(user *model.User) bool {
	return user != nil && user.Enable && (user.IsPanelOwner || (user.AllowClientActivity && user.Can(model.PermAccessInbounds)))
}

func clientActivityScope(db *gorm.DB, user *model.User) *gorm.DB {
	query := db.Table("accounts a")
	if user.IsPanelOwner {
		return query
	}
	return query.Where(database.ActivityOwnerSQL+" = ?", user.Id)
}

func ClientActivitySetting(user *model.User, email string) (*bool, error) {
	if !CanUseClientActivity(user) {
		return nil, nil
	}
	var row model.Account
	err := clientActivityScope(database.GetDB(), user).Select("a.id,a.activity_since").
		Where("LOWER(TRIM(a.email)) = ?", accountKey(email)).Take(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	on := row.ActivitySince > 0
	return &on, nil
}

var refreshActivityAccounts = make(chan struct{}, 1)

func SetClientActivity(user *model.User, email string, enabled bool) error {
	if !CanUseClientActivity(user) {
		return gorm.ErrRecordNotFound
	}
	err := database.SnapshotTransaction(database.GetDB(), func(tx *gorm.DB) error {
		var row model.Account
		if err := clientActivityScope(tx, user).Select("a.id,a.activity_since").
			Where("LOWER(TRIM(a.email)) = ?", accountKey(email)).Take(&row).Error; err != nil {
			return err
		}
		if (row.ActivitySince > 0) == enabled {
			return nil
		}
		var since int64
		if enabled {
			since = time.Now().UnixNano()
		}
		return tx.Table("accounts").Where("id = ?", row.Id).UpdateColumns(map[string]any{"activity_since": since, "activity_hidden": false}).Error
	})
	if err == nil {
		requestClientActivityRefresh()
	}
	return err
}

func requestClientActivityRefresh() {
	select {
	case refreshActivityAccounts <- struct{}{}:
	default:
	}
}

type ClientActivityPurgeFilter struct {
	Details  bool
	Sessions bool
	From     int64
	Before   int64
}

func PurgeClientActivity(user *model.User, accountID int) error {
	return PurgeClientActivityFiltered(user, accountID, ClientActivityPurgeFilter{Details: true, Sessions: true})
}

// PurgeClientActivityFiltered deletes only the selected logs. The purge marker
// covers the same time range so buffered updates from older connections cannot
// recreate a deleted row. Other categories and dates keep receiving updates.
func PurgeClientActivityFiltered(user *model.User, accountID int, filter ClientActivityPurgeFilter) error {
	if !CanUseClientActivity(user) || accountID < 0 {
		return gorm.ErrRecordNotFound
	}
	if (!filter.Details && !filter.Sessions) || (filter.Before != 0 && filter.From >= filter.Before) {
		return errors.New("invalid activity purge filter")
	}
	return database.SnapshotTransaction(database.GetDB(), func(tx *gorm.DB) error {
		scope := clientActivityScope(tx, user).Select("a.id")
		if accountID > 0 {
			var account model.Account
			scope = scope.Where("a.id = ?", accountID)
			if err := scope.Session(&gorm.Session{}).Take(&account).Error; err != nil {
				return err
			}
		}
		deletedAt := time.Now().UnixMilli()
		purge := func(session bool, timestamp string, table any) error {
			read := tx.Where("account_id IN (?)", scope)
			if filter.Before != 0 {
				read = read.Where(timestamp+" >= ? AND "+timestamp+" < ?", filter.From, filter.Before)
			}
			if err := read.Delete(table).Error; err != nil {
				return err
			}
			// A later purge over the same dates supersedes older markers in this scope.
			older := tx.Where("account_id IN (?) AND session = ?", scope, session)
			if filter.Before != 0 {
				older = older.Where("before_time > 0 AND from_time >= ? AND before_time <= ?", filter.From, filter.Before)
			}
			if err := older.Delete(&model.ClientActivityPurge{}).Error; err != nil {
				return err
			}
			return tx.Exec(`INSERT INTO client_activity_purges(account_id,session,from_time,before_time,deleted_at)
				SELECT id,?,?,?,? FROM accounts WHERE id IN (?) AND activity_since > 0`,
				session, filter.From, filter.Before, deletedAt, scope).Error
		}
		if filter.Details {
			if err := purge(false, "bucket", &model.ClientConnectionActivity{}); err != nil {
				return err
			}
		}
		if filter.Sessions {
			if err := purge(true, "started_at", &model.ClientActivitySession{}); err != nil {
				return err
			}
		}
		if accountID > 0 && filter.Sessions && filter.Details && filter.From == 0 && filter.Before == 0 {
			return tx.Table("accounts").Where("id = ?", accountID).UpdateColumn("activity_hidden", true).Error
		}
		return nil
	})
}

type clientActivityEvent struct {
	Email             string
	Epoch             int64
	IP                string
	Domain            string
	Start             int64
	Elapsed           int64
	Completed         bool
	ConnectionID      string
	Tag               string
	Protocol          string
	Seen              int64
	Upload            int64
	Download          int64
	Native            bool
	InboundID         int
	Observed          bool
	VolumeUnavailable bool
	TunnelID          string
}

type monitoredClient struct {
	ID    int
	Email string
	Epoch int64
}

func monitoredClients(db *gorm.DB) ([]monitoredClient, error) {
	var clients []monitoredClient
	err := db.Model(&model.Account{}).Select("id,email,activity_since AS epoch").Where("activity_since > 0").Find(&clients).Error
	return clients, err
}

// StartClientActivity uses a private socket shared with the bundled core.
// It batches observations and rechecks the enrollment epoch in the write
// transaction, so buffered reports cannot repopulate activity after disabling.
func StartClientActivity(ctx context.Context) (string, error) {
	dir, err := os.MkdirTemp("", "vpnui-activity-")
	if err != nil {
		return "", err
	}
	// A custom TMPDIR can be too long for a Unix-domain socket address.
	if len(filepath.Join(dir, "activity.sock")) >= 104 {
		_ = os.Remove(dir)
		dir, err = os.MkdirTemp("/tmp", "vpnui-activity-")
		if err != nil {
			return "", err
		}
	}
	listener, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: filepath.Join(dir, "activity.sock"), Net: "unixgram"})
	if err != nil {
		os.RemoveAll(dir)
		return "", err
	}
	xray.SetClientActivityDir(dir)
	events := make(chan clientActivityEvent, clientActivityBatchLimit)
	native := newNativeActivitySink(events)
	go func() {
		buffer := make([]byte, 4096)
		for {
			n, _, err := listener.ReadFromUnix(buffer)
			if err != nil {
				return
			}
			var event clientActivityEvent
			if json.Unmarshal(buffer[:n], &event) == nil {
				select {
				case events <- event:
				default:
				}
			}
		}
	}()
	ready := make(chan struct{})
	go func() {
		defer os.RemoveAll(dir)
		defer listener.Close()
		defer xray.ClearClientActivityDir(dir)
		defer clearNativeActivitySink(native)
		produceClientActivity(ctx, dir, events, ready, native)
	}()
	<-ready
	return dir, nil
}

func produceClientActivity(ctx context.Context, dir string, events <-chan clientActivityEvent, ready chan<- struct{}, native *nativeActivitySink) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	batch := make([]clientActivityEvent, 0, clientActivityBatchLimit)
	var published, publishedTunnels string
	publish := func() {
		rows, err := monitoredClients(database.GetDB())
		if err != nil {
			native.accounts.Store(nil)
			_ = os.Remove(filepath.Join(dir, "accounts.json"))
			_ = os.Remove(filepath.Join(dir, "tunnels.json"))
			published, publishedTunnels = "", ""
			return
		}
		accounts := make(map[string]int64, len(rows))
		for _, row := range rows {
			accounts[accountKey(row.Email)] = row.Epoch
		}
		native.accounts.Store(&accounts)
		publishActivityMap(dir, "accounts", accounts, &published)
		if bindings, err := native.tunnelBindings(); err == nil {
			publishActivityMap(dir, "tunnels", bindings, &publishedTunnels)
		} else {
			_ = os.Remove(filepath.Join(dir, "tunnels.json"))
			publishedTunnels = ""
		}
	}
	publish()
	close(ready)
	var nextSweep time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-refreshActivityAccounts:
			publish()
		case event := <-events:
			if len(batch) < cap(batch) {
				batch = append(batch, event)
			}
		case now := <-tick.C:
			if len(batch) > 0 {
				if err := persistClientActivity(batch, now); err != nil {
					logger.Warning("client activity collection:", err)
				}
				batch = batch[:0]
			}
			publish()
			if now.After(nextSweep) {
				if err := pruneClientActivity(now); err != nil {
					logger.Warning("client activity retention:", err)
				}
				nextSweep = now.Add(time.Minute)
			}
		}
	}
}

func publishActivityMap(dir, name string, value any, published *string) {
	data, err := json.Marshal(value)
	if err != nil || string(data) == *published {
		return
	}
	temp := filepath.Join(dir, name+".tmp")
	if err := os.WriteFile(temp, data, 0600); err != nil {
		return
	}
	if err := os.Rename(temp, filepath.Join(dir, name+".json")); err == nil {
		*published = string(data)
	}
}

func pruneClientActivity(now time.Time) error {
	cutoff := now.Add(-clientActivityRetention).UnixMilli()
	boundary := activityBucket(cutoff)
	return database.GetDB().Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("bucket < ? OR (bucket = ? AND last_seen < ?)", boundary, boundary, cutoff).
			Delete(&model.ClientConnectionActivity{}).Error; err != nil {
			return err
		}
		if err := tx.Where("started_at < ?", cutoff).Delete(&model.ClientActivitySession{}).Error; err != nil {
			return err
		}
		return tx.Where("deleted_at < ?", cutoff).Delete(&model.ClientActivityPurge{}).Error
	})
}

func activityBucket(t int64) int64 {
	const hour = int64(time.Hour / time.Millisecond)
	return t / hour * hour
}

func activityDomain(raw string) string {
	name := strings.TrimSuffix(strings.ToLower(raw), ".")
	if len(name) > 253 || !strings.Contains(name, ".") {
		return ""
	}
	if _, err := netip.ParseAddr(name); err == nil {
		return ""
	}
	for _, label := range strings.Split(name, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return ""
		}
		for _, ch := range label {
			if !((ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '-') {
				return ""
			}
		}
	}
	return name
}

func persistClientActivity(events []clientActivityEvent, now time.Time) error {
	return database.SnapshotTransaction(database.GetDB(), func(tx *gorm.DB) error {
		clients, err := monitoredClients(tx)
		if err != nil {
			return err
		}
		byEmail := make(map[string]monitoredClient, len(clients))
		for _, client := range clients {
			byEmail[accountKey(client.Email)] = client
		}
		cutoff := now.Add(-clientActivityRetention).UnixMilli()
		activeAccounts := make(map[int]bool)
		var accountIDs []int
		for _, event := range events {
			client := byEmail[event.Email]
			if client.ID != 0 && client.Epoch == event.Epoch && event.Start >= cutoff && event.Start <= now.UnixMilli()+5000 && !activeAccounts[client.ID] {
				activeAccounts[client.ID] = true
				accountIDs = append(accountIDs, client.ID)
			}
		}
		if len(accountIDs) == 0 {
			return nil
		}

		// Read only markers for accounts in this batch, in the same transaction
		// as the activity writes so a concurrent purge still invalidates the batch.
		byAccount := make(map[int][]model.ClientActivityPurge)
		for start := 0; start < len(accountIDs); start += 400 {
			ids := accountIDs[start:min(start+400, len(accountIDs))]
			var purges []model.ClientActivityPurge
			if err := tx.Where("account_id IN ? AND deleted_at >= ?", ids, cutoff).Find(&purges).Error; err != nil {
				return err
			}
			for _, purge := range purges {
				byAccount[purge.AccountID] = append(byAccount[purge.AccountID], purge)
			}
		}
		inboundIDs := map[int]bool{}
		socksTags := map[string]bool{}
		var tunnelTracks map[string]*nativeClientActivity
		for _, event := range events {
			if event.Native && event.InboundID > 0 {
				inboundIDs[event.InboundID] = true
			}
			if !event.Native && event.Protocol == "socks" && event.Tag != "" {
				socksTags[event.Tag] = true
			}
			if event.TunnelID != "" && tunnelTracks == nil {
				tunnelTracks = map[string]*nativeClientActivity{}
				if sink := activeNativeActivity.Load(); sink != nil {
					tunnelTracks = sink.tunnelHistory(now)
				}
			}
		}
		tags := map[int]string{}
		relays := map[string]bool{}
		if len(socksTags) != 0 {
			keys := make([]string, 0, len(socksTags))
			for tag := range socksTags {
				keys = append(keys, tag)
			}
			var relayTags []string
			if err := tx.Model(&model.Inbound{}).Where("tag IN ? AND protocol IN ?", keys, []model.Protocol{model.SSH, model.MTPROTO}).Pluck("tag", &relayTags).Error; err != nil {
				return err
			}
			for _, tag := range relayTags {
				relays[tag] = true
			}
		}
		if len(inboundIDs) != 0 {
			ids := make([]int, 0, len(inboundIDs))
			for id := range inboundIDs {
				ids = append(ids, id)
			}
			var inbounds []model.Inbound
			if err := tx.Select("id", "tag").Where("id IN ?", ids).Find(&inbounds).Error; err != nil {
				return err
			}
			for _, inbound := range inbounds {
				tags[inbound.Id] = inbound.Tag
			}
		}
		sessions := make(map[string]model.ClientActivitySession)
		type bucketKey struct {
			account    int
			ip, domain string
			bucket     int64
		}
		rows := make(map[bucketKey]model.ClientConnectionActivity, len(events))
		for _, event := range events {
			if !event.Native && event.Protocol == "socks" && relays[event.Tag] {
				continue // the native service has the original IP and connection identity
			}
			client := byEmail[event.Email]
			if client.ID == 0 || client.Epoch != event.Epoch || event.Start < cutoff || event.Start > now.UnixMilli()+5000 {
				continue
			}
			isSession := event.ConnectionID != ""
			if event.TunnelID != "" {
				track := tunnelTracks[event.TunnelID]
				if track == nil || isSession || event.Domain == "" ||
					track.event.Email != event.Email || track.event.Epoch != event.Epoch || track.event.Start > event.Start {
					continue
				}
				if end := track.invalidatedAt.Load(); end != 0 {
					if event.Start >= end {
						continue
					}
					event.Elapsed = min(event.Elapsed, end-event.Start)
				}
				event.IP = track.event.IP
			}
			if activityEventPurged(byAccount[client.ID], event.Start, isSession) {
				continue
			}
			ip := activitySourceIP(event.IP)
			if ip == "" && event.TunnelID == "" && !(event.Native && isSession && event.IP == "") {
				continue
			}
			if isSession {
				if validSessionEvent(event, now.UnixMilli()) {
					if event.Native && event.Tag == "" {
						event.Tag = tags[event.InboundID]
					}
					row := sessions[event.ConnectionID]
					if row.ID == "" {
						row = model.ClientActivitySession{ID: event.ConnectionID, AccountID: client.ID, Epoch: client.Epoch, StartedAt: event.Start,
							Tag: event.Tag, Protocol: event.Protocol, IP: ip, Observed: event.Observed, VolumeUnavailable: event.VolumeUnavailable}
					}
					row.LastSeen = max(row.LastSeen, min(event.Seen, now.UnixMilli()))
					row.Upload = max(row.Upload, event.Upload)
					row.Download = max(row.Download, event.Download)
					row.Observed = row.Observed || event.Observed
					if event.Completed {
						row.EndedAt = max(row.EndedAt, min(event.Seen, now.UnixMilli()))
					}
					sessions[event.ConnectionID] = row
				}
				continue
			}
			domain := activityDomain(event.Domain)
			if event.Completed && (domain == "" || event.Elapsed < 0 || event.Elapsed > clientActivityRetention.Milliseconds()) {
				continue
			}
			key := bucketKey{client.ID, ip, domain, activityBucket(event.Start)}
			row, exists := rows[key]
			if !exists {
				row = model.ClientConnectionActivity{AccountID: key.account, IP: key.ip, Domain: key.domain, Bucket: key.bucket, FirstSeen: event.Start}
			}
			row.FirstSeen = min(row.FirstSeen, event.Start)
			if event.Completed {
				row.LastSeen = max(row.LastSeen, min(event.Start+event.Elapsed, now.UnixMilli()))
			} else {
				row.Connections++
				row.LastSeen = max(row.LastSeen, event.Start)
			}
			rows[key] = row
		}
		if err := persistActivitySessions(tx, sessions); err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		batch := make([]model.ClientConnectionActivity, 0, len(rows))
		for _, row := range rows {
			batch = append(batch, row)
		}
		return tx.Clauses(clause.OnConflict{DoUpdates: clause.Assignments(map[string]any{
			"first_seen":  gorm.Expr("MIN(first_seen, excluded.first_seen)"),
			"last_seen":   gorm.Expr("MAX(last_seen, excluded.last_seen)"),
			"connections": gorm.Expr("connections + excluded.connections"),
		})}).CreateInBatches(batch, 160).Error
	})
}

func activityEventPurged(purges []model.ClientActivityPurge, started int64, session bool) bool {
	for _, purge := range purges {
		if purge.Session == session && started <= purge.DeletedAt &&
			(purge.BeforeTime == 0 || (started >= purge.FromTime && started < purge.BeforeTime)) {
			return true
		}
	}
	return false
}

func validSessionEvent(event clientActivityEvent, now int64) bool {
	return len(event.ConnectionID) == 26 && len(event.Tag) <= 256 && len(event.Protocol) <= 64 &&
		event.Seen >= event.Start && event.Seen <= now+5000 && event.Upload >= 0 && event.Download >= 0
}

func persistActivitySessions(tx *gorm.DB, sessions map[string]model.ClientActivitySession) error {
	if len(sessions) == 0 {
		return nil
	}
	rows := make([]model.ClientActivitySession, 0, len(sessions))
	for _, row := range sessions {
		rows = append(rows, row)
	}
	return tx.Clauses(clause.OnConflict{DoUpdates: clause.Assignments(map[string]any{
		"last_seen": gorm.Expr("MAX(last_seen, excluded.last_seen)"),
		"ended_at":  gorm.Expr("MAX(ended_at, excluded.ended_at)"),
		"upload":    gorm.Expr("MAX(upload, excluded.upload)"),
		"download":  gorm.Expr("MAX(download, excluded.download)"),
		"observed":  gorm.Expr("MAX(COALESCE(observed, 0), excluded.observed)"),
	})}).CreateInBatches(rows, 160).Error
}

type ClientActivityListRow struct {
	ID       int    `json:"id"`
	Email    string `json:"email"`
	Comment  string `json:"comment"`
	Owner    string `json:"owner,omitempty"`
	Enabled  bool   `json:"enabled"`
	IPs      int    `json:"ips"`
	LastSeen int64  `json:"lastSeen"`
}

func ClientActivityList(user *model.User, before int, search string) ([]ClientActivityListRow, error) {
	return ClientActivityListScoped(user, before, search, false)
}

func ClientActivityListScoped(user *model.User, before int, search string, resellerOnly bool) ([]ClientActivityListRow, error) {
	rows := []ClientActivityListRow{}
	if !CanUseClientActivity(user) {
		return nil, gorm.ErrRecordNotFound
	}
	cutoff := time.Now().Add(-clientActivityRetention).UnixMilli()
	// Page the account rows before aggregating, keeping the query bounded on large panels.
	query := clientActivityScope(database.GetDB(), user).
		Select("a.id,a.email,a.comment,"+database.AccountOwnerNameSQL+" AS owner,(a.activity_since>0) AS enabled").
		Where("((a.activity_since>0 AND NOT a.activity_hidden) OR EXISTS (SELECT 1 FROM client_connection_activities WHERE account_id=a.id AND last_seen>=?) OR EXISTS (SELECT 1 FROM client_activity_sessions WHERE account_id=a.id AND started_at>=?))", cutoff, cutoff)
	if resellerOnly {
		query = query.Where("EXISTS (SELECT 1 FROM users u WHERE u.id = (" + database.ActivityOwnerSQL + ") AND (u.is_reseller = 1 OR (u.is_panel_owner = 0 AND u.id > 0)))")
	}
	if before > 0 {
		query = query.Where("a.id < ?", before)
	}
	if search = strings.TrimSpace(search); search != "" {
		query = query.Where("(instr(LOWER(a.email),LOWER(?))>0 OR instr(LOWER(a.comment),LOWER(?))>0)", search, search)
	}
	if err := query.Order("a.id DESC").Limit(ActivityPageSize + 1).Scan(&rows).Error; err != nil || len(rows) == 0 {
		return rows, err
	}
	ids := make([]int, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
	}
	var totals []struct {
		AccountID, IPs int
		LastSeen       int64
	}
	if err := database.GetDB().Model(&model.ClientConnectionActivity{}).
		Select("account_id,COUNT(DISTINCT NULLIF(ip,'')) AS ips,MAX(last_seen) AS last_seen").Where("account_id IN ? AND last_seen>=?", ids, cutoff).
		Group("account_id").Scan(&totals).Error; err != nil {
		return nil, err
	}
	byAccount := make(map[int]int, len(rows))
	for i := range rows {
		byAccount[rows[i].ID] = i
	}
	for _, total := range totals {
		row := &rows[byAccount[total.AccountID]]
		row.IPs, row.LastSeen = total.IPs, total.LastSeen
	}
	return rows, nil
}

type clientActivityIP struct {
	Online   bool   `json:"online"`
	IP       string `json:"ip"`
	LastSeen int64  `json:"lastSeen"`
	Operator string `json:"operator"`
	Region   string `json:"region"`
	City     string `json:"city"`
}

type clientActivityDomain struct {
	Domain      string `json:"domain"`
	FirstSeen   int64  `json:"firstSeen"`
	LastSeen    int64  `json:"lastSeen"`
	Connections int64  `json:"connections"`
}

type clientActivitySession struct {
	model.ClientActivitySession
	Online      bool   `json:"online"`
	InboundName string `json:"inboundName,omitempty" gorm:"-"`
}

type ClientActivityDetails struct {
	Sessions     []clientActivitySession `json:"sessions"`
	MoreSessions bool                    `json:"moreSessions"`
	IPs          []clientActivityIP      `json:"ips"`
	Domains      []clientActivityDomain  `json:"domains"`
	MoreIPs      bool                    `json:"moreIPs"`
	MoreSites    bool                    `json:"moreSites"`
}

func ClientActivityDetailsFor(ctx context.Context, user *model.User, id int, ipPage, sitePage, sessionPage int, language string) (ClientActivityDetails, error) {
	out := ClientActivityDetails{IPs: []clientActivityIP{}, Domains: []clientActivityDomain{}, Sessions: []clientActivitySession{}}
	if !CanUseClientActivity(user) || id < 1 {
		return out, gorm.ErrRecordNotFound
	}
	const pageSize = 25
	cutoff := time.Now().Add(-clientActivityRetention).UnixMilli()
	read := func() error {
		return database.GetDB().Transaction(func(tx *gorm.DB) error {
			var account model.Account
			if err := clientActivityScope(tx, user).Select("a.id,a.activity_since").Where("a.id = ?", id).Take(&account).Error; err != nil {
				return err
			}
			if err := readClientOnlineWindows(tx, id, account.ActivitySince, cutoff, time.Now().UnixMilli(),
				pageSize, max(0, sessionPage-1)*pageSize, &out.Sessions); err != nil {
				return err
			}
			tags := make(map[string]bool)
			for _, row := range out.Sessions {
				if row.Tag != "" {
					tags[row.Tag] = true
				}
			}
			names := make(map[string]string)
			if len(tags) > 0 {
				keys := make([]string, 0, len(tags))
				for tag := range tags {
					keys = append(keys, tag)
				}
				var inbounds []model.Inbound
				if err := tx.Model(&model.Inbound{}).Select("tag", "MIN(remark) AS remark").
					Where("tag IN ?", keys).Group("tag").Having("COUNT(DISTINCT remark) = 1").
					Scan(&inbounds).Error; err != nil {
					return err
				}
				for _, inbound := range inbounds {
					names[inbound.Tag] = strings.TrimSpace(inbound.Remark)
				}
			}
			for i := range out.Sessions {
				row := &out.Sessions[i]
				row.InboundName = names[row.Tag]
			}
			activity := tx.Model(&model.ClientConnectionActivity{}).Where("account_id = ? AND last_seen >= ?", id, cutoff)
			if err := activity.Session(&gorm.Session{}).Where("ip <> ''").Select("ip,MAX(last_seen) AS last_seen").
				Group("ip").Order("last_seen DESC, ip").Offset(max(0, ipPage-1) * pageSize).Limit(pageSize + 1).Scan(&out.IPs).Error; err != nil {
				return err
			}
			var online []string
			if len(out.IPs) != 0 {
				if err := readClientActivityOnlineIPs(tx, account.Id, account.ActivitySince, &online); err != nil {
					return err
				}
			}
			onlineSet := make(map[string]bool, len(online))
			for _, ip := range online {
				onlineSet[ip] = true
			}
			for i := range out.IPs {
				out.IPs[i].Online = onlineSet[out.IPs[i].IP]
			}

			return activity.Where("domain <> ''").Select("domain,MIN(first_seen) AS first_seen,MAX(last_seen) AS last_seen," +
				"SUM(connections) AS connections").
				Group("domain").Order("last_seen DESC, domain").Offset(max(0, sitePage-1) * pageSize).Limit(pageSize + 1).Scan(&out.Domains).Error
		})
	}
	if err := read(); err != nil {
		return out, err
	}
	out.MoreSessions = len(out.Sessions) > pageSize
	out.Sessions = out.Sessions[:min(len(out.Sessions), pageSize)]
	out.MoreIPs = len(out.IPs) > pageSize
	out.MoreSites = len(out.Domains) > pageSize
	out.IPs = out.IPs[:min(len(out.IPs), pageSize)]
	out.Domains = out.Domains[:min(len(out.Domains), pageSize)]
	enrichClientActivityIPs(out.IPs, language)
	if len(out.IPs) != 0 && ClientActivityOnlineGeoEnabled() {
		fillOnlineActivityLocations(ctx, out.IPs, onlineActivityLocation)
	}
	return out, nil
}

// Closing a proxy flow does not mean the client went offline. Bridge short
// gaps between proxy flows, while respecting explicit native disconnects.
const clientActivityIdle = 50 * time.Second

const clientActivityFlowQuery = `WITH flows AS (
	SELECT *, CASE WHEN COALESCE(ip, '') = '' THEN id ELSE '' END AS unidentified,
		MAX(started_at, COALESCE(last_seen, 0), COALESCE(ended_at, 0)) AS seen,
		protocol IN ('vless', 'vmess', 'trojan', 'shadowsocks', 'socks', 'http', 'mixed',
			'hysteria', 'hysteria2', 'tuic', 'anytls', 'naive', 'wireguard') AS proxy_flow
	FROM client_activity_sessions WHERE account_id = @id AND started_at >= @cutoff
), coverage AS (
	SELECT *, seen + CASE WHEN proxy_flow THEN @gap ELSE 0 END AS covered_until,
		epoch = @epoch AND @epoch > 0 AND seen >= @now - @gap
			AND (proxy_flow OR COALESCE(ended_at, 0) = 0) AS live
	FROM flows
)

`

func readClientOnlineWindows(tx *gorm.DB, id int, epoch, cutoff, now int64, pageSize, offset int, out *[]clientActivitySession) error {
	return tx.Raw(clientActivityFlowQuery+`,
ordered AS (
	SELECT *, MAX(covered_until) OVER (
		PARTITION BY epoch, ip, unidentified, tag, protocol ORDER BY started_at, id
		ROWS BETWEEN UNBOUNDED PRECEDING AND 1 PRECEDING
	) AS previous_seen
	FROM coverage
), grouped AS (
	SELECT *, SUM(CASE WHEN previous_seen IS NULL OR started_at > previous_seen THEN 1 ELSE 0 END) OVER (
		PARTITION BY epoch, ip, unidentified, tag, protocol ORDER BY started_at, id ROWS UNBOUNDED PRECEDING
	) AS window_id
	FROM ordered
)
SELECT MIN(id) AS id, epoch, ip, MIN(started_at) AS started_at, MAX(seen) AS last_seen,
	CASE WHEN MAX(live) THEN 0 ELSE MAX(seen) END AS ended_at,
	MAX(live) AS online,
	COUNT(*) > 1 OR MAX(proxy_flow OR COALESCE(observed, 0) OR COALESCE(ended_at, 0) = 0 AND NOT live) AS observed,
	CASE WHEN MIN(tag) = MAX(tag) THEN MIN(tag) ELSE '' END AS tag,
	CASE WHEN MIN(protocol) = MAX(protocol) THEN MIN(protocol) ELSE '' END AS protocol,
	SUM(upload) AS upload, SUM(download) AS download,
	MAX(COALESCE(volume_unavailable, 0)) AS volume_unavailable
FROM grouped GROUP BY epoch, ip, unidentified, tag, protocol, window_id
ORDER BY started_at DESC, id DESC LIMIT @limit OFFSET @offset`,
		sql.Named("id", id), sql.Named("epoch", epoch), sql.Named("cutoff", cutoff),
		sql.Named("now", now), sql.Named("gap", clientActivityIdle.Milliseconds()), sql.Named("limit", pageSize+1), sql.Named("offset", offset),
	).Scan(out).Error
}

// ClientActivityOnlineIPs returns live addresses without the historical or
// geographic lookups used by the full report.
func ClientActivityOnlineIPs(ctx context.Context, user *model.User, id int) ([]string, error) {
	out := []string{}
	if !CanUseClientActivity(user) || id < 1 {
		return out, gorm.ErrRecordNotFound
	}
	err := database.GetDB().WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var account model.Account
		if err := clientActivityScope(tx, user).Select("a.id,a.activity_since").Where("a.id = ?", id).Take(&account).Error; err != nil {
			return err
		}
		return readClientActivityOnlineIPs(tx, account.Id, account.ActivitySince, &out)
	})
	return out, err
}

func readClientActivityOnlineIPs(tx *gorm.DB, id int, epoch int64, out *[]string) error {
	now := time.Now()
	return tx.Raw(clientActivityFlowQuery+"SELECT DISTINCT ip FROM coverage WHERE live AND ip <> ''",
		sql.Named("id", id), sql.Named("epoch", epoch), sql.Named("cutoff", now.Add(-clientActivityRetention).UnixMilli()),
		sql.Named("now", now.UnixMilli()), sql.Named("gap", clientActivityIdle.Milliseconds()),
	).Scan(out).Error
}

func enrichClientActivityIPs(rows []clientActivityIP, language string) {
	if len(rows) == 0 {
		return
	}
	dir := config.GetBinFolderPath()
	city, _ := maxminddb.Open(filepath.Join(dir, "GeoLite2-City.mmdb"))
	if city != nil {
		defer city.Close()
	}
	asn, _ := maxminddb.Open(filepath.Join(dir, "GeoLite2-ASN.mmdb"))
	if asn != nil {
		defer asn.Close()
	}
	lang, _, _ := strings.Cut(language, "-")
	localName := func(names map[string]string) string {
		if names[lang] != "" {
			return names[lang]
		}
		return names["en"]
	}
	for i := range rows {
		row := &rows[i]
		ip := net.ParseIP(row.IP)
		if city != nil {
			type named struct {
				Names map[string]string `maxminddb:"names"`
			}
			var location struct {
				City         named   `maxminddb:"city"`
				Subdivisions []named `maxminddb:"subdivisions"`
			}
			if city.Lookup(ip, &location) == nil {
				row.City = localName(location.City.Names)
				if len(location.Subdivisions) > 0 {
					row.Region = localName(location.Subdivisions[0].Names)
				}
			}
		}
		if asn != nil {
			var network struct {
				Organization string `maxminddb:"autonomous_system_organization"`
			}
			if asn.Lookup(ip, &network) == nil {
				row.Operator = network.Organization
			}
		}
	}
}
