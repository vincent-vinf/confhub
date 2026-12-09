// Package storage implements ConfHub's transactional PostgreSQL/MySQL store.
package storage

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	mysqlsql "github.com/go-sql-driver/mysql"
	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database"
	migratemysql "github.com/golang-migrate/migrate/v4/database/mysql"
	migratepg "github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	_ "github.com/lib/pq"
	gormmysql "gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

//go:embed migrations/*/*.sql
var migrations embed.FS

const SchemaVersion = 2

type Store struct {
	db                 *gorm.DB
	pool               *sql.DB
	dialect            string
	readOnly           atomic.Bool
	managementReadOnly atomic.Bool
	userReplication    bool // Set before startup.
}

var ErrReadOnly = errors.New("instance is read-only")

// DisableWrites also protects callers outside the HTTP management boundary.
func (s *Store) DisableWrites() { s.readOnly.Store(true) }

// Edge replicas reject managed changes but still persist replication, presence
// and local audit data. Database replicas use DisableWrites instead.
func (s *Store) DisableManagementWrites() { s.managementReadOnly.Store(true) }

func (s *Store) writable() error {
	if s.managementReadOnly.Load() {
		return ErrReadOnly
	}
	return s.localWritable()
}

func (s *Store) localWritable() error {
	if s.readOnly.Load() {
		return ErrReadOnly
	}
	return nil
}

// CheckSchema performs only SELECTs; migration drivers may initialize tables
// even when only inspecting their version, so replicas must not use them.
func (s *Store) CheckSchema(ctx context.Context) error {
	var row struct {
		Version int
		Dirty   bool
	}
	if err := s.db.WithContext(ctx).Table("schema_migrations").Take(&row).Error; err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	if row.Dirty {
		return fmt.Errorf("database schema version %d is dirty", row.Version)
	}
	if row.Version != SchemaVersion {
		return fmt.Errorf("schema version %d; expected %d: migrate the writable database first", row.Version, SchemaVersion)
	}
	return nil
}

func Open(ctx context.Context, dialect, dsn string) (*Store, error) {
	driver, err := driverName(dialect)
	if err != nil {
		return nil, err
	}
	if dialect == "mysql" {
		cfg, err := mysqlsql.ParseDSN(dsn)
		if err != nil {
			return nil, err
		}
		cfg.ParseTime = true
		cfg.MultiStatements = false
		cfg.Timeout = 5 * time.Second
		dsn = cfg.FormatDSN()
	}
	db, err := sql.Open(driver, dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(20)
	db.SetMaxIdleConns(5)
	db.SetConnMaxLifetime(30 * time.Minute)
	if err = db.PingContext(ctx); err != nil {
		db.Close()
		return nil, err
	}
	var dialector gorm.Dialector = postgres.New(postgres.Config{Conn: db})
	if dialect == "mysql" {
		dialector = gormmysql.New(gormmysql.Config{Conn: db})
	}
	orm, err := gorm.Open(dialector, &gorm.Config{
		TranslateError: true,
		// Mutations spanning multiple tables use explicit transactions below.
		SkipDefaultTransaction: true,
		DisableAutomaticPing:   true,
		// Queries may contain configuration bodies or password hashes.
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		db.Close()
		return nil, err
	}
	return &Store{db: orm, pool: db, dialect: dialect}, nil
}

func driverName(dialect string) (string, error) {
	switch dialect {
	case "postgres":
		return "postgres", nil
	case "mysql":
		return "mysql", nil
	default:
		return "", fmt.Errorf("unsupported database %q", dialect)
	}
}
func (s *Store) Close() error                   { return s.pool.Close() }
func (s *Store) Ping(ctx context.Context) error { return s.pool.PingContext(ctx) }

// Migrate uses its own connection pool. initializeOnly refuses to upgrade an
// existing schema; upgrades must be explicitly requested via `confhub migrate`.
func Migrate(dialect, dsn string, initializeOnly bool) (err error) {
	driver, err := driverName(dialect)
	if err != nil {
		return err
	}
	if dialect == "mysql" {
		cfg, e := mysqlsql.ParseDSN(dsn)
		if e != nil {
			return e
		}
		cfg.MultiStatements = true
		cfg.Timeout = 5 * time.Second
		dsn = cfg.FormatDSN()
	}
	db, err := sql.Open(driver, dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	var adapter database.Driver
	if dialect == "postgres" {
		adapter, err = migratepg.WithInstance(db, &migratepg.Config{})
	} else {
		adapter, err = migratemysql.WithInstance(db, &migratemysql.Config{})
	}
	if err != nil {
		return err
	}
	source, err := iofs.New(migrations, "migrations/"+dialect)
	if err != nil {
		adapter.Close()
		return err
	}
	m, err := migrate.NewWithInstance("iofs", source, dialect, adapter)
	if err != nil {
		source.Close()
		adapter.Close()
		return err
	}
	defer func() { a, b := m.Close(); err = errors.Join(err, a, b) }()
	version, dirty, err := m.Version()
	if err != nil && !errors.Is(err, migrate.ErrNilVersion) {
		return err
	}
	if dirty {
		return fmt.Errorf("database schema version %d is dirty; repair schema before migration", version)
	}

	if err == nil && version > SchemaVersion {
		return fmt.Errorf("database schema version %d is newer than supported %d; use an empty database or a matching binary", version, SchemaVersion)
	}

	if initializeOnly && err == nil {
		if version != SchemaVersion {
			return fmt.Errorf("schema version %d; expected %d: run confhub migrate", version, SchemaVersion)
		}
		return nil
	}
	err = m.Up()
	if errors.Is(err, migrate.ErrNoChange) {
		return nil
	}
	return err
}
