package xray

import (
	"errors"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
)

// ErrNotFound is returned by Get* helpers when no row matches.
var ErrNotFound = errors.New("not found")

// Store is the SQLite-backed persistence layer for entries, subscriptions,
// nodes and overrides. Pure Go (glebarez/modernc sqlite) so it cross-compiles
// without CGO.
type Store struct {
	db *gorm.DB
}

// Open opens (creating if absent) the database at dsn and migrates the schema.
// dsn is a file path, or ":memory:" for tests.
func Open(dsn string) (*Store, error) {
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		return nil, err
	}
	// WAL + a busy timeout so concurrent daemon goroutines don't trip "locked".
	for _, p := range []string{"PRAGMA journal_mode=WAL", "PRAGMA busy_timeout=5000", "PRAGMA foreign_keys=ON"} {
		if err := db.Exec(p).Error; err != nil {
			return nil, err
		}
	}
	if err := db.AutoMigrate(&Subscription{}, &SubNode{}, &SubNodeOverride{}, &XrayEntry{}, &Inbound{}, &InboundUser{}, &TrafficBucket{}, &TrafficTotal{}, &Setting{}, &VPN{}); err != nil {
		return nil, err
	}
	return &Store{db: db}, nil
}

// Close closes the underlying database.
func (s *Store) Close() error {
	sqlDB, err := s.db.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

// DB exposes the gorm handle for higher layers that need raw access.
func (s *Store) DB() *gorm.DB { return s.db }

// ---- Subscriptions ---------------------------------------------------------

// CreateSubscription validates + inserts a subscription. Name must be unique.
func (s *Store) CreateSubscription(sub *Subscription) error {
	name, err := ValidName(sub.Name)
	if err != nil {
		return err
	}
	sub.Name = name
	if sub.UserAgent == "" {
		sub.UserAgent = DefaultSubUserAgent
	}
	return s.db.Create(sub).Error
}

func (s *Store) GetSubscription(id uint) (*Subscription, error) {
	var sub Subscription
	err := s.db.First(&sub, id).Error
	return one(&sub, err)
}

func (s *Store) GetSubscriptionByName(name string) (*Subscription, error) {
	var sub Subscription
	err := s.db.Where("name = ?", NormalizeName(name)).First(&sub).Error
	return one(&sub, err)
}

func (s *Store) ListSubscriptions() ([]Subscription, error) {
	var subs []Subscription
	err := s.db.Order("name").Find(&subs).Error
	return subs, err
}

// UpdateSubscription saves all fields of an existing subscription.
func (s *Store) UpdateSubscription(sub *Subscription) error {
	return s.db.Save(sub).Error
}

// SetSubEnabled toggles a subscription and recomputes its nodes' active flags.
func (s *Store) SetSubEnabled(id uint, enabled bool) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&Subscription{}).Where("id = ?", id).Update("enabled", enabled).Error; err != nil {
			return err
		}
		return recomputeActive(tx, id)
	})
}

// DeleteSubscription removes a subscription and all its nodes + overrides.
func (s *Store) DeleteSubscription(id uint) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("sub_id = ?", id).Delete(&SubNode{}).Error; err != nil {
			return err
		}
		if err := tx.Where("sub_id = ?", id).Delete(&SubNodeOverride{}).Error; err != nil {
			return err
		}
		return tx.Delete(&Subscription{}, id).Error
	})
}

// ---- Nodes -----------------------------------------------------------------

// ReplaceNodes atomically swaps the entire node set for a subscription (volatile
// semantics) and recomputes active flags. Durable overrides are untouched, so a
// prior manual disable still applies to any node whose fingerprint returns.
func (s *Store) ReplaceNodes(subID uint, nodes []SubNode) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("sub_id = ?", subID).Delete(&SubNode{}).Error; err != nil {
			return err
		}
		for i := range nodes {
			nodes[i].ID = 0 // fresh autoincrement => ascending == insertion order
			nodes[i].SubID = subID
			if err := tx.Create(&nodes[i]).Error; err != nil {
				return err
			}
		}
		return recomputeActive(tx, subID)
	})
}

// NodesForSub returns all nodes for a subscription in insertion order.
func (s *Store) NodesForSub(subID uint) ([]SubNode, error) {
	var ns []SubNode
	err := s.db.Where("sub_id = ?", subID).Order("id").Find(&ns).Error
	return ns, err
}

// ActiveNodes returns only the active nodes for a subscription, in order.
func (s *Store) ActiveNodes(subID uint) ([]SubNode, error) {
	var ns []SubNode
	err := s.db.Where("sub_id = ? AND active = ?", subID, true).Order("id").Find(&ns).Error
	return ns, err
}

// NodeNameByFingerprint returns a node's display name for a fingerprint, or the
// fingerprint itself if no such node is stored.
func (s *Store) NodeNameByFingerprint(fp string) string {
	var n SubNode
	if err := s.db.Where("fingerprint = ?", fp).First(&n).Error; err == nil {
		return n.Name
	}
	return fp
}

// SetNodeLatency records a node's last measured round-trip (0 = unknown/failed).
// Keyed by fingerprint so it survives the volatile row churn of a refresh.
func (s *Store) SetNodeLatency(subID uint, fingerprint string, ms int) error {
	return s.db.Model(&SubNode{}).
		Where("sub_id = ? AND fingerprint = ?", subID, fingerprint).
		Update("last_latency_ms", ms).Error
}

// DisabledFingerprints returns the set of node fingerprints a subscription has a
// durable disable-override for.
func (s *Store) DisabledFingerprints(subID uint) (map[string]bool, error) {
	var overrides []SubNodeOverride
	if err := s.db.Where("sub_id = ? AND disabled = ?", subID, true).Find(&overrides).Error; err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(overrides))
	for _, o := range overrides {
		out[o.Fingerprint] = true
	}
	return out, nil
}

// PinnedFingerprints returns a subscription's pinned node fingerprints, in
// the order they were first overridden.
func (s *Store) PinnedFingerprints(subID uint) ([]string, error) {
	var overrides []SubNodeOverride
	if err := s.db.Where("sub_id = ? AND pinned = ?", subID, true).Order("id").Find(&overrides).Error; err != nil {
		return nil, err
	}
	out := make([]string, len(overrides))
	for i, o := range overrides {
		out[i] = o.Fingerprint
	}
	return out, nil
}

// SetNodePinned pins or unpins a node (durable, by fingerprint). Pinning
// also enables it. Recomputes active flags: a pinned node is always loaded.
func (s *Store) SetNodePinned(subID uint, fingerprint string, pinned bool) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		ov := SubNodeOverride{SubID: subID, Fingerprint: fingerprint, Pinned: pinned}
		cols := []string{"pinned"}
		if pinned {
			cols = append(cols, "disabled")
		}
		if err := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "sub_id"}, {Name: "fingerprint"}},
			DoUpdates: clause.AssignmentColumns(cols),
		}).Create(&ov).Error; err != nil {
			return err
		}
		return recomputeActive(tx, subID)
	})
}

// ClearPins unpins every node of a subscription.
func (s *Store) ClearPins(subID uint) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&SubNodeOverride{}).Where("sub_id = ?", subID).Update("pinned", false).Error; err != nil {
			return err
		}
		return recomputeActive(tx, subID)
	})
}

// SetNodeDisabled upserts a durable override and recomputes active flags.
// Disabling a node also unpins it.
func (s *Store) SetNodeDisabled(subID uint, fingerprint string, disabled bool) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		ov := SubNodeOverride{SubID: subID, Fingerprint: fingerprint, Disabled: disabled}
		cols := []string{"disabled"}
		if disabled {
			cols = append(cols, "pinned")
		}
		if err := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "sub_id"}, {Name: "fingerprint"}},
			DoUpdates: clause.AssignmentColumns(cols),
		}).Create(&ov).Error; err != nil {
			return err
		}
		return recomputeActive(tx, subID)
	})
}

// recomputeActive derives each node's Active flag (never set directly):
// active = sub enabled AND not overridden-off AND (pinned OR within the first
// EffectiveCap() non-disabled, unpinned nodes in insertion order). Overridden-off
// and pinned nodes do not consume cap.
func recomputeActive(tx *gorm.DB, subID uint) error {
	var sub Subscription
	if err := tx.First(&sub, subID).Error; err != nil {
		return err
	}
	var nodes []SubNode
	if err := tx.Where("sub_id = ?", subID).Order("id").Find(&nodes).Error; err != nil {
		return err
	}
	var overrides []SubNodeOverride
	if err := tx.Where("sub_id = ?", subID).Find(&overrides).Error; err != nil {
		return err
	}
	off := make(map[string]bool, len(overrides))
	pinned := make(map[string]bool, len(overrides))
	for _, o := range overrides {
		if o.Disabled {
			off[o.Fingerprint] = true
		}
		if o.Pinned {
			pinned[o.Fingerprint] = true
		}
	}

	capN := sub.EffectiveCap()
	kept := 0
	for i := range nodes {
		want := false
		if sub.Enabled && !off[nodes[i].Fingerprint] {
			if pinned[nodes[i].Fingerprint] {
				want = true
			} else if kept < capN {
				want = true
				kept++
			}
		}
		if nodes[i].Active != want {
			if err := tx.Model(&SubNode{}).Where("id = ?", nodes[i].ID).Update("active", want).Error; err != nil {
				return err
			}
		}
	}
	return nil
}

// ---- Entries ---------------------------------------------------------------

func (s *Store) CreateEntry(e *XrayEntry) error {
	name, err := ValidName(e.Name)
	if err != nil {
		return err
	}
	e.Name = name
	return s.db.Create(e).Error
}

func (s *Store) GetEntry(id uint) (*XrayEntry, error) {
	var e XrayEntry
	err := s.db.First(&e, id).Error
	return one(&e, err)
}

func (s *Store) GetEntryByName(name string) (*XrayEntry, error) {
	var e XrayEntry
	err := s.db.Where("name = ?", NormalizeName(name)).First(&e).Error
	return one(&e, err)
}

func (s *Store) ListEntries() ([]XrayEntry, error) {
	var es []XrayEntry
	err := s.db.Order("name").Find(&es).Error
	return es, err
}

func (s *Store) UpdateEntry(e *XrayEntry) error { return s.db.Save(e).Error }

// SetEntryDialers sets the Dialer of several entries (id → dialer) in one
// transaction: either all are written or none.
func (s *Store) SetEntryDialers(dialers map[uint]string) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		for id, d := range dialers {
			if err := tx.Model(&XrayEntry{}).Where("id = ?", id).Update("dialer", d).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) DeleteEntry(id uint) error { return s.db.Delete(&XrayEntry{}, id).Error }

// RenameEntry renames an entry and, atomically, everything bound to it by
// name: every master's Dialer (xray:old → xray:new), every inbound Target
// (master:old / xray:old), every reverse tunnel leaving by it, and the entry's
// traffic history (its outbound tag).
func (s *Store) RenameEntry(id uint, newName string) error {
	name, err := ValidName(newName)
	if err != nil {
		return err
	}
	return s.db.Transaction(func(tx *gorm.DB) error {
		var e XrayEntry
		if err := tx.First(&e, id).Error; err != nil {
			return err
		}
		old := e.Name
		if old == name {
			return nil
		}
		if err := tx.Model(&XrayEntry{}).Where("id = ?", id).Update("name", name).Error; err != nil {
			return err
		}
		if err := cascadeRename(tx, RefXray, old, name); err != nil {
			return err
		}
		if err := renameInboundTargets(tx, old, name); err != nil {
			return err
		}
		return moveTrafficTag(tx, KindOutbound, OutboundTag(old), OutboundTag(name), name)
	})
}

// RenameSubscription renames a subscription and cascades into every master's
// Dialer that references it (xraysub:old → xraysub:new), atomically.
func (s *Store) RenameSubscription(id uint, newName string) error {
	name, err := ValidName(newName)
	if err != nil {
		return err
	}
	return s.db.Transaction(func(tx *gorm.DB) error {
		var sub Subscription
		if err := tx.First(&sub, id).Error; err != nil {
			return err
		}
		old := sub.Name
		if old == name {
			return nil
		}
		if err := tx.Model(&Subscription{}).Where("id = ?", id).Update("name", name).Error; err != nil {
			return err
		}
		return cascadeRename(tx, RefXraySub, old, name)
	})
}

// cascadeRename rewrites the given ref kind old→new across every master's Dialer.
func cascadeRename(tx *gorm.DB, kind, old, name string) error {
	var masters []XrayEntry
	if err := tx.Where("dialer <> ''").Find(&masters).Error; err != nil {
		return err
	}
	for _, m := range masters {
		nd, changed := RenameDialerRef(m.Dialer, kind, old, name)
		if changed {
			if err := tx.Model(&XrayEntry{}).Where("id = ?", m.ID).Update("dialer", nd).Error; err != nil {
				return err
			}
		}
	}
	return nil
}

// renameInboundTargets repoints every inbound whose Target names the entry
// (master:old or xray:old) at its new name.
func renameInboundTargets(tx *gorm.DB, old, name string) error {
	var ins []Inbound
	if err := tx.Find(&ins).Error; err != nil {
		return err
	}
	for _, in := range ins {
		kind, n, err := ParseTarget(in.Target)
		if err != nil || (kind != KindMaster && kind != KindXray) || NormalizeName(n) != NormalizeName(old) {
			continue
		}
		if err := tx.Model(&Inbound{}).Where("id = ?", in.ID).Update("target", kind+":"+name).Error; err != nil {
			return err
		}
	}
	var ents []XrayEntry
	if err := tx.Where("reverse <> ''").Find(&ents).Error; err != nil {
		return err
	}
	for _, e := range ents {
		kind, n, err := ParseTarget(e.Reverse)
		if err != nil || (kind != KindMaster && kind != KindXray) || NormalizeName(n) != NormalizeName(old) {
			continue
		}
		if err := tx.Model(&XrayEntry{}).Where("id = ?", e.ID).Update("reverse", kind+":"+name).Error; err != nil {
			return err
		}
	}
	return nil
}

// RetargetTunnel points every inbound leaving by reverse tunnel old at name.
func (s *Store) RetargetTunnel(old, name string) error {
	return s.db.Model(&Inbound{}).Where("target = ?", KindReverse+":"+old).Update("target", KindReverse+":"+name).Error
}

// moveTrafficTag carries a tag's traffic history (hourly buckets + lifetime
// total) over to a new tag, adding into any rows the new tag already has.
func moveTrafficTag(tx *gorm.DB, kind, oldTag, newTag, name string) error {
	if oldTag == newTag {
		return tx.Model(&TrafficTotal{}).Where("kind = ? AND tag = ?", kind, newTag).Update("name", name).Error
	}
	var buckets []TrafficBucket
	if err := tx.Where("kind = ? AND tag = ?", kind, oldTag).Find(&buckets).Error; err != nil {
		return err
	}
	for _, b := range buckets {
		if err := tx.Clauses(clause.OnConflict{
			Columns: []clause.Column{{Name: "kind"}, {Name: "tag"}, {Name: "hour_unix"}},
			DoUpdates: clause.Assignments(map[string]any{
				"up":   gorm.Expr("up + ?", b.Up),
				"down": gorm.Expr("down + ?", b.Down),
			}),
		}).Create(&TrafficBucket{Kind: kind, Tag: newTag, HourUnix: b.HourUnix, Up: b.Up, Down: b.Down}).Error; err != nil {
			return err
		}
	}
	if err := tx.Where("kind = ? AND tag = ?", kind, oldTag).Delete(&TrafficBucket{}).Error; err != nil {
		return err
	}
	var total TrafficTotal
	err := tx.Where("kind = ? AND tag = ?", kind, oldTag).First(&total).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := tx.Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "kind"}, {Name: "tag"}},
		DoUpdates: clause.Assignments(map[string]any{
			"up":   gorm.Expr("up + ?", total.Up),
			"down": gorm.Expr("down + ?", total.Down),
			"name": name,
		}),
	}).Create(&TrafficTotal{Kind: kind, Tag: newTag, Name: name, Up: total.Up, Down: total.Down, UpdatedAt: total.UpdatedAt}).Error; err != nil {
		return err
	}
	return tx.Delete(&TrafficTotal{}, total.ID).Error
}

// NamesExist reports whether every given entry name exists.
func (s *Store) NamesExist(names []string) (missing []string) {
	for _, n := range names {
		if _, err := s.GetEntryByName(n); err != nil {
			missing = append(missing, n)
		}
	}
	return missing
}

// SubNamesExist reports whether every given subscription name exists.
func (s *Store) SubNamesExist(names []string) (missing []string) {
	for _, n := range names {
		if _, err := s.GetSubscriptionByName(n); err != nil {
			missing = append(missing, n)
		}
	}
	return missing
}

func (s *Store) SetEntryEnabled(id uint, enabled bool) error {
	return s.db.Model(&XrayEntry{}).Where("id = ?", id).Update("enabled", enabled).Error
}

// DeleteAllConfig wipes inbounds, entries, subscriptions and their volatile
// nodes/overrides — used by a "replace" import. Traffic history is preserved.
func (s *Store) DeleteAllConfig() error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		for _, m := range []any{&Inbound{}, &XrayEntry{}, &Subscription{}, &SubNode{}, &SubNodeOverride{}} {
			if err := tx.Where("1 = 1").Delete(m).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// ---- Inbounds --------------------------------------------------------------

// CreateInbound validates + inserts an inbound, assigning a free listen port
// when none was set.
func (s *Store) CreateInbound(in *Inbound) error {
	name, err := ValidName(in.Name)
	if err != nil {
		return err
	}
	in.Name = name
	if _, _, err := ParseTarget(in.Target); err != nil {
		return err
	}
	if in.Port == 0 && !IsUnixInbound(*in) {
		if err := s.assignInboundPort(in); err != nil {
			return err
		}
	}
	return s.db.Create(in).Error
}

// assignInboundPort picks the lowest free port in range not used by any inbound.
func (s *Store) assignInboundPort(in *Inbound) error {
	var existing []Inbound
	if err := s.db.Find(&existing).Error; err != nil {
		return err
	}
	used := make(map[int]bool)
	for _, e := range existing {
		if e.Port != 0 {
			used[e.Port] = true
		}
	}
	p := nextFreePort(used)
	if p == 0 {
		return errors.New("no free inbound ports in range")
	}
	in.Port = p
	return nil
}

func (s *Store) GetInbound(id uint) (*Inbound, error) {
	var in Inbound
	err := s.db.First(&in, id).Error
	return one(&in, err)
}

func (s *Store) GetInboundByName(name string) (*Inbound, error) {
	var in Inbound
	err := s.db.Where("name = ?", NormalizeName(name)).First(&in).Error
	return one(&in, err)
}

func (s *Store) ListInbounds() ([]Inbound, error) {
	var ins []Inbound
	err := s.db.Order("name").Find(&ins).Error
	return ins, err
}

func (s *Store) UpdateInbound(in *Inbound) error { return s.db.Save(in).Error }

func (s *Store) DeleteInbound(id uint) error { return s.db.Delete(&Inbound{}, id).Error }

func (s *Store) SetInboundEnabled(id uint, enabled bool) error {
	return s.db.Model(&Inbound{}).Where("id = ?", id).Update("enabled", enabled).Error
}

// DuplicateInbound clones an inbound under newName with FRESH credentials
// (uuid/password/reality keys/tls cert) and endpoint, so the copy is an
// independent server sharing only the source's shape (protocol/transport/
// security/target). PublicHost is carried over.
func (s *Store) DuplicateInbound(id uint, newName string) (*Inbound, error) {
	src, err := s.GetInbound(id)
	if err != nil {
		return nil, err
	}
	dup := *src
	dup.ID = 0
	dup.Name = defaultCopyName(newName, src.Name)
	dup.Port = 0
	dup.UUID = ""
	dup.Password = ""
	dup.RealityPrivateKey, dup.RealityPublicKey, dup.RealityShortID = "", "", ""
	dup.TLSCert, dup.TLSKey = "", ""
	if IsCaddyXHTTP(*src) {
		dup.Listen = CaddySocketListen(dup.Name)
		dup.Path = ""
		path, err := NewXHTTPPath()
		if err != nil {
			return nil, err
		}
		dup.Path = path
		dup.ClientEmail = sanitizeKey(dup.Name) + "@xhttp.local"
	}
	if src.HasFront() && src.Network == "xhttp" {
		// The front tells its inbounds apart by path.
		if dup.Path, err = NewXHTTPPath(); err != nil {
			return nil, err
		}
	}
	dup.CreatedAt, dup.UpdatedAt = time.Time{}, time.Time{}
	dup.Enabled = true // a copy is a new server: it starts on, even off a disabled source
	if err := Materialize(&dup); err != nil {
		return nil, err
	}
	if err := s.CreateInbound(&dup); err != nil {
		return nil, err
	}
	return &dup, nil
}

// DuplicateEntry clones an entry (outbound + dialer) under newName. The outbound
// JSON is copied verbatim — an outbound describes a remote server, so a duplicate
// is intentionally identical apart from its name.
func (s *Store) DuplicateEntry(id uint, newName string) (*XrayEntry, error) {
	src, err := s.GetEntry(id)
	if err != nil {
		return nil, err
	}
	dup := &XrayEntry{Name: defaultCopyName(newName, src.Name), Outbound: src.Outbound, Enabled: src.Enabled, Dialer: src.Dialer, Via: src.Via, Spoof: src.Spoof, Mux: src.Mux, Reverse: src.Reverse}
	if err := s.CreateEntry(dup); err != nil {
		return nil, err
	}
	return dup, nil
}

// defaultCopyName returns newName, or "<src> copy" when newName is blank.
func defaultCopyName(newName, src string) string {
	if NormalizeName(newName) != "" {
		return newName
	}
	return src + " copy"
}

// one maps gorm's ErrRecordNotFound to ErrNotFound and returns the row otherwise.
func one[T any](v *T, err error) (*T, error) {
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return v, nil
}
