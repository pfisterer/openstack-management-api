package nodestore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/pfisterer/openstack-management-api/internal/common"
	"github.com/pfisterer/openstack-management-api/internal/core/model"
	"go.uber.org/zap"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var _ Store = (*PostgresStore)(nil)

// ── GORM row models ────────────────────────────────────────────────────────────
// One table: a thin indexed shell around a JSONB `data` blob holding the full
// node. The extra columns exist only for querying.

type nodeRow struct {
	ID                 string  `gorm:"primaryKey;column:id"`
	ParentID           *string `gorm:"column:parent_id;index"`
	Kind               string  `gorm:"column:kind;index"`
	Status             string  `gorm:"column:status;index"`
	Owner              string  `gorm:"column:owner;index"`
	ProjectID          string  `gorm:"column:project_id;index;not null;default:''"`
	AdminScope         []byte  `gorm:"column:admin_scope;type:jsonb;not null"`
	EligibleRequesters []byte  `gorm:"column:eligible_requesters;type:jsonb;not null"`
	DataJSON           []byte  `gorm:"column:data;type:jsonb;not null"`
}

func (nodeRow) TableName() string { return "nodes" }

type identityRow struct {
	ID       string `gorm:"primaryKey;column:id"`
	DataJSON []byte `gorm:"column:data;type:jsonb;not null"`
}

func (identityRow) TableName() string { return "identities" }

// personMarkRow is a mark of a person (Store.SetPersonMark): one row per person and mark, kept apart from the nodes so it outlives every project of theirs.
type personMarkRow struct {
	Person string    `gorm:"primaryKey;column:person"`
	Mark   string    `gorm:"primaryKey;column:mark"`
	SetAt  time.Time `gorm:"column:set_at;not null"`
}

func (personMarkRow) TableName() string { return "person_marks" }

// ── Store ──────────────────────────────────────────────────────────────────────

type PostgresStore struct {
	db  *gorm.DB
	log *zap.SugaredLogger
}

// DB exposes the connection so that the API-token store can share this pool
// rather than opening a second one against the same shared Postgres, whose
// connection budget is the reason for the limits set below.
func (s *PostgresStore) DB() *gorm.DB { return s.db }

// openPostgres connects, waiting up to a minute for Postgres: since the NetworkPolicies a new pod is let through only a moment after it starts, so the first attempts can be refused although nothing is wrong. Each refused attempt is a warning; wrong credentials or a missing database end it at once (openDBWithRetry).
func openPostgres(dsn string, log *zap.SugaredLogger) (*gorm.DB, error) {
	db, err := openDBWithRetry(context.Background(), dbStartupPolicy, log, postgres.Open(dsn), nil)
	if err != nil {
		return nil, fmt.Errorf("postgres: connect: %w", err)
	}
	return db, nil
}

func NewPostgresStore(dsn string, log *zap.SugaredLogger) (*PostgresStore, error) {
	db, err := openPostgres(dsn, log)
	if err != nil {
		return nil, err
	}

	// Cap how many connections this service may hold open.
	//
	// GORM has no pool of its own — the driver hands gorm.Open a plain *sql.DB, so
	// the pool is database/sql's, and its default for MaxOpenConns is UNLIMITED.
	// Gin runs one goroutine per request and nothing here bounds concurrency, so a
	// burst or a hot loop could open as many connections as there are in-flight
	// requests.
	//
	// That matters because this is a single shared Postgres with max_connections
	// 100 (3 reserved), and PowerDNS reads its zones from it: exhausting the
	// instance would not read as "the API is slow", it would read as "DNS stopped
	// answering". Three services at 10 each leaves the rest of the cluster ample
	// room, and 10 is far above anything measured (the idle floor is 2).
	//
	// MaxIdleConns is raised from the default 2 so the reconciler's five-minute
	// burst does not reconnect every time.
	//
	// Deliberately NOT setting ConnMaxLifetime: the usual Kubernetes argument for
	// it — stale connections after a Postgres restart or a service-IP change — is
	// already handled by pgx, whose ResetSession discards closed connections and
	// pings any that sat idle for more than a second before reuse.
	sqlDB, err := db.DB()
	if err != nil {
		return nil, fmt.Errorf("postgres: reach underlying sql.DB: %w", err)
	}
	sqlDB.SetMaxOpenConns(10)
	sqlDB.SetMaxIdleConns(5)
	if err := db.AutoMigrate(&nodeRow{}, &identityRow{}, &personMarkRow{}); err != nil {
		return nil, fmt.Errorf("postgres: migrate: %w", err)
	}
	// AutoMigrate above adds what the model needs; this removes what it no
	// longer has. The second half does not happen by itself — see the note on
	// legacyTables.
	if err := dropLegacyTables(db, log); err != nil {
		return nil, fmt.Errorf("postgres: %w", err)
	}
	if err := renameNodeFields(db, log); err != nil {
		return nil, fmt.Errorf("postgres: %w", err)
	}
	if err := bindNodeFields(db, log); err != nil {
		return nil, fmt.Errorf("postgres: %w", err)
	}
	if err := factBindingCounts(db, log); err != nil {
		return nil, fmt.Errorf("postgres: %w", err)
	}
	// Fatal, unlike the end dates: nothing reads the former fields any more, so a node written before they are migrated would lose its budget settings, and a reader its role.
	if err := migrateCaps(db, log); err != nil {
		return nil, fmt.Errorf("postgres: caps: %w", err)
	}
	// Fatal: nothing reads projects in the tree any more (allocation_leaves, 25.11.2026). One transaction, checked before it commits.
	if _, err := migrateAllocationLeaves(db, log, false); err != nil {
		return nil, fmt.Errorf("postgres: allocation leaves: %w", err)
	}
	// Not fatal: every reader understands the former spellings too, so a failure leaves the service working and the migration runs again at the next start.
	if err := normalizeEndDates(db, log); err != nil {
		log.Warnw("Stored end dates not written as days", "error", err)
	}
	return &PostgresStore{db: db, log: log}, nil
}

// ── Conversion helpers ─────────────────────────────────────────────────────────

func mustMarshalPG(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("json.Marshal: %v", err))
	}
	return b
}

func toNodeRow(n model.Node) nodeRow {
	// Usage is a response-only computed field — never persist it.
	n.Usage = nil
	// So is what the projects below use: it changes with every provider pass.
	n.SubtreeInUse = nil
	// So are a project's allocations and an allocation's project: they are nodes of their own.
	n.Allocations = nil
	n.Project = nil
	// So are the caps inherited from above: a stored copy would go stale the moment a budget above changes its own.
	n.InheritedCaps = nil
	// And how the caller of a listing sees the node.
	n.ViewerRelation = ""
	n.MembersHidden = 0
	// Every write passes here, so this is where no node's history outgrows its cap.
	model.CapHistory(&n)
	return nodeRow{
		ID:                 n.ID,
		ParentID:           n.ParentID,
		Kind:               n.Kind,
		Status:             n.Status,
		Owner:              n.Owner,
		ProjectID:          n.ProjectID,
		AdminScope:         mustMarshalPG(n.AdminScope),
		EligibleRequesters: mustMarshalPG(n.EligibleRequesters),
		DataJSON:           mustMarshalPG(n),
	}
}

func fromNodeRow(r nodeRow) (model.Node, error) {
	var n model.Node
	return n, json.Unmarshal(r.DataJSON, &n)
}

func fromNodeRows(rows []nodeRow) ([]model.Node, error) {
	out := make([]model.Node, 0, len(rows))
	for _, r := range rows {
		n, err := fromNodeRow(r)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, nil
}

// normalizeLimit maps limit <= 0 to -1 (GORM's "no LIMIT" sentinel).
func normalizeLimit(limit int) int {
	if limit <= 0 {
		return -1
	}
	return limit
}

func normalizeOffset(offset int) int {
	if offset < 0 {
		return 0
	}
	return offset
}

// jsonbContainsAny appends OR conditions that check whether a jsonb array column
// contains any of the given string values using the @> containment operator.
// The ORs are parenthesized explicitly so the clause composes correctly with
// other AND-joined filters in the same query.
func jsonbContainsAny(db *gorm.DB, column string, tokens []string) *gorm.DB {
	cond, args := jsonbContainsAnyCond(column, tokens)
	return db.Where(cond, args...)
}

// jsonbContainsAnyCond is jsonbContainsAny as a condition, for use inside a
// larger OR.
func jsonbContainsAnyCond(column string, tokens []string) (string, []any) {
	if len(tokens) == 0 {
		return "FALSE", nil
	}
	conds := make([]string, len(tokens))
	args := make([]any, len(tokens))
	for i, token := range tokens {
		conds[i] = column + " @> ?::jsonb"
		args[i] = string(mustMarshalPG([]string{token}))
	}
	return "(" + strings.Join(conds, " OR ") + ")", args
}

// authorizedUsersContainAnyCond matches a node whose authorized users (inside the data blob, [{"token": …, "role": …}]) hold any of the tokens.
func authorizedUsersContainAnyCond(tokens []string) (string, []any) {
	if len(tokens) == 0 {
		return "FALSE", nil
	}
	conds := make([]string, len(tokens))
	args := make([]any, len(tokens))
	for i, token := range tokens {
		conds[i] = "data->'authorized_users' @> ?::jsonb"
		args[i] = string(mustMarshalPG([]map[string]string{{"token": token}}))
	}
	return "(" + strings.Join(conds, " OR ") + ")", args
}

// ── Store implementation ───────────────────────────────────────────────────────

func (s *PostgresStore) IsEmpty(ctx context.Context) (bool, error) {
	models := []any{&identityRow{}, &nodeRow{}}
	for _, m := range models {
		var count int64
		if err := s.db.WithContext(ctx).Model(m).Count(&count).Error; err != nil {
			return false, err
		}
		if count > 0 {
			return false, nil
		}
	}
	return true, nil
}

func (s *PostgresStore) Seed(ctx context.Context, identities []common.Identity, nodes []model.Node) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("TRUNCATE TABLE identities, nodes").Error; err != nil {
			return err
		}
		for _, ident := range identities {
			row := identityRow{ID: ident.ID, DataJSON: mustMarshalPG(ident)}
			if err := tx.Create(&row).Error; err != nil {
				return err
			}
		}
		for _, n := range nodes {
			row := toNodeRow(n)
			if err := tx.Create(&row).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *PostgresStore) ListIdentities(ctx context.Context) ([]common.Identity, error) {
	var rows []identityRow
	if err := s.db.WithContext(ctx).Order("id").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]common.Identity, 0, len(rows))
	for _, r := range rows {
		var ident common.Identity
		if err := json.Unmarshal(r.DataJSON, &ident); err != nil {
			return nil, err
		}
		out = append(out, ident)
	}
	return out, nil
}

// ListParticipants loads the leaves and derives distinct participant emails in
// Go. Participants live inside the JSONB `data` blob (owner + authorized-user
// tokens); at the current scale a full scan is fine.
func (s *PostgresStore) ListParticipants(ctx context.Context) ([]string, error) {
	var rows []nodeRow
	if err := s.db.WithContext(ctx).Where("kind = ?", model.KindProject).Find(&rows).Error; err != nil {
		return nil, err
	}
	nodes, err := fromNodeRows(rows)
	if err != nil {
		return nil, err
	}
	return ParticipantEmails(nodes), nil
}

func (s *PostgresStore) GetNode(ctx context.Context, id string) (*model.Node, error) {
	var row nodeRow
	err := s.db.WithContext(ctx).First(&row, "id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	n, err := fromNodeRow(row)
	if err != nil {
		return nil, err
	}
	return &n, nil
}

// applyNodeQuery translates a NodeQuery into WHERE clauses. Shared by ListNodes
// and CountNodes so a page and its total can never disagree about what matches.
func applyNodeQuery(db *gorm.DB, q NodeQuery) *gorm.DB {
	if len(q.IDs) > 0 {
		db = db.Where("id IN ?", q.IDs)
	}
	if len(q.ParentIDs) > 0 {
		db = db.Where("parent_id IN ?", q.ParentIDs)
	}
	if len(q.Kinds) > 0 {
		db = db.Where("kind IN ?", q.Kinds)
	}
	if len(q.ProjectIDs) > 0 {
		db = db.Where("project_id IN ?", q.ProjectIDs)
	}
	if len(q.Statuses) > 0 {
		db = db.Where("status IN ?", q.Statuses)
	}
	if q.Owner != "" {
		db = db.Where("owner = ?", q.Owner)
	}
	if len(q.AdminScopeAny) > 0 {
		db = jsonbContainsAny(db, "admin_scope", q.AdminScopeAny)
	}
	if len(q.EligibleAny) > 0 {
		db = jsonbContainsAny(db, "eligible_requesters", q.EligibleAny)
	}
	if r := q.Responsible; r != nil {
		// An empty Owner matches nobody, as in matchesQuery; "owner = ''" would match every budget.
		ownerCond, ownerArgs := "FALSE", []any(nil)
		if r.Owner != "" {
			ownerCond, ownerArgs = "owner = ?", []any{r.Owner}
		}
		adminCond, adminArgs := jsonbContainsAnyCond("admin_scope", r.AdminAny)
		memberCond, memberArgs := authorizedUsersContainAnyCond(r.MemberAny)
		args := append(append(ownerArgs, adminArgs...), memberArgs...)
		db = db.Where("("+ownerCond+" OR "+adminCond+" OR "+memberCond+")", args...)
	}
	return db
}

func (s *PostgresStore) ListNodes(ctx context.Context, q NodeQuery, limit, offset int) ([]model.Node, error) {
	db := applyNodeQuery(s.db.WithContext(ctx), q)

	var rows []nodeRow
	err := db.Order("id ASC").
		Limit(normalizeLimit(limit)).Offset(normalizeOffset(offset)).
		Find(&rows).Error
	if err != nil {
		return nil, err
	}
	return fromNodeRows(rows)
}

func (s *PostgresStore) CountNodes(ctx context.Context, q NodeQuery) (int, error) {
	var n int64
	if err := applyNodeQuery(s.db.WithContext(ctx), q).Model(&nodeRow{}).Count(&n).Error; err != nil {
		return 0, err
	}
	return int(n), nil
}

func (s *PostgresStore) UpsertNode(ctx context.Context, n model.Node) error {
	row := toNodeRow(n)
	return s.db.WithContext(ctx).Clauses(clause.OnConflict{UpdateAll: true}).Create(&row).Error
}

// UpdateNode reads the row under a row lock (SELECT … FOR UPDATE) and writes
// fn's result in the same transaction, so nothing another writer committed in
// between can be overwritten by a stale copy.
func (s *PostgresStore) UpdateNode(ctx context.Context, id string, fn func(n *model.Node) error) (bool, error) {
	updated := false
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row nodeRow
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&row, "id = ?", id).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		n, err := fromNodeRow(row)
		if err != nil {
			return err
		}
		if err := fn(&n); err != nil {
			if errors.Is(err, ErrSkipUpdate) {
				return nil
			}
			return err
		}
		n.ID = id
		out := toNodeRow(n)
		if err := tx.Clauses(clause.OnConflict{UpdateAll: true}).Create(&out).Error; err != nil {
			return err
		}
		updated = true
		return nil
	})
	return updated, err
}

// DeleteNodeIf deletes under the same row lock, after checking pred against the
// row as it is now.
func (s *PostgresStore) DeleteNodeIf(ctx context.Context, id string, pred func(n model.Node) bool) (bool, error) {
	deleted := false
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var row nodeRow
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).First(&row, "id = ?", id).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		n, err := fromNodeRow(row)
		if err != nil {
			return err
		}
		if !pred(n) {
			return nil
		}
		if err := tx.Where("id = ?", id).Delete(&nodeRow{}).Error; err != nil {
			return err
		}
		deleted = true
		return nil
	})
	return deleted, err
}

// CountChildren counts direct children per parent and kind in one grouped query.
func (s *PostgresStore) CountChildren(ctx context.Context, parentIDs []string) (map[string]ChildCounts, error) {
	if len(parentIDs) == 0 {
		return map[string]ChildCounts{}, nil
	}
	var rows []struct {
		ParentID string
		Kind     string
		N        int
	}
	if err := s.db.WithContext(ctx).
		Model(&nodeRow{}).
		Select("parent_id, kind, count(*) as n").
		Where("parent_id IN ?", parentIDs).
		Group("parent_id, kind").
		Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("count children: %w", err)
	}
	counts := make(map[string]ChildCounts, len(rows))
	for _, r := range rows {
		c := counts[r.ParentID]
		c.add(r.Kind, r.N)
		counts[r.ParentID] = c
	}
	return counts, nil
}

func (s *PostgresStore) DeleteNodes(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	return s.db.WithContext(ctx).Where("id IN ?", ids).Delete(&nodeRow{}).Error
}

func (s *PostgresStore) HasPersonMark(ctx context.Context, person, mark string) (bool, error) {
	var count int64
	if err := s.db.WithContext(ctx).Model(&personMarkRow{}).Where("person = ? AND mark = ?", person, mark).Count(&count).Error; err != nil {
		return false, err
	}
	return count > 0, nil
}

func (s *PostgresStore) SetPersonMark(ctx context.Context, person, mark string, on bool) error {
	if !on {
		return s.db.WithContext(ctx).Where("person = ? AND mark = ?", person, mark).Delete(&personMarkRow{}).Error
	}
	row := personMarkRow{Person: person, Mark: mark, SetAt: time.Now().UTC()}
	return s.db.WithContext(ctx).Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error
}
