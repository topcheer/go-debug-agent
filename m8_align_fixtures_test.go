package debugagent

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"testing"
)

// M8 step 2: fixtures shared by the alignment tests of the seven existing
// contract tools (m8_align_*_test.go). Each test empties the registry it
// looks at and restores it afterwards.

// m8Connector is a driver that never connects; the *sql.DB built from it has
// live Stats() (all zero), which is what the pool tools report.
type m8Connector struct{}

func (m8Connector) Connect(context.Context) (driver.Conn, error) { return m8Conn{}, nil }
func (m8Connector) Driver() driver.Driver                        { return m8Driver{} }

type m8Driver struct{}

func (m8Driver) Open(string) (driver.Conn, error) { return m8Conn{}, nil }

type m8Conn struct{}

func (m8Conn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("not implemented") }
func (m8Conn) Close() error                        { return nil }
func (m8Conn) Begin() (driver.Tx, error)           { return nil, errors.New("not implemented") }

func withRegisteredDB(t *testing.T, name string) *sql.DB {
	t.Helper()
	db := sql.OpenDB(m8Connector{})
	RegisterDatabase(name, db)
	t.Cleanup(func() {
		dbPoolRegistryMu.Lock()
		delete(registeredDBs, name)
		dbPoolRegistryMu.Unlock()
		_ = db.Close()
	})
	return db
}

func withOnlyDBs(t *testing.T) {
	t.Helper()
	dbPoolRegistryMu.Lock()
	saved := registeredDBs
	registeredDBs = map[string]*sql.DB{}
	dbPoolRegistryMu.Unlock()
	t.Cleanup(func() {
		dbPoolRegistryMu.Lock()
		registeredDBs = saved
		dbPoolRegistryMu.Unlock()
	})
}

// m8RedisCmd is a go-redis style string command: the production code calls
// Result() on it through reflection.
type m8RedisCmd struct {
	val string
	err error
}

func (c *m8RedisCmd) Result() (string, error) { return c.val, c.err }

type m8RedisClient struct{ fail bool }

func (c *m8RedisClient) Ping(context.Context) *m8RedisCmd {
	if c.fail {
		return &m8RedisCmd{err: errors.New("connection refused")}
	}
	return &m8RedisCmd{val: "PONG"}
}

func withOnlyRedisClients(t *testing.T) {
	t.Helper()
	redisRegistryMu.Lock()
	saved := registeredRedisClients
	registeredRedisClients = map[string]any{}
	redisRegistryMu.Unlock()
	t.Cleanup(func() {
		redisRegistryMu.Lock()
		registeredRedisClients = saved
		redisRegistryMu.Unlock()
	})
}

func withOnlySessionStores(t *testing.T) {
	t.Helper()
	securityMu.Lock()
	saved := registeredSessionStores
	registeredSessionStores = map[string]any{}
	securityMu.Unlock()
	t.Cleanup(func() {
		securityMu.Lock()
		registeredSessionStores = saved
		securityMu.Unlock()
	})
}

func withOnlyJobs(t *testing.T) {
	t.Helper()
	schedulerMu.Lock()
	saved := scheduledJobs
	scheduledJobs = map[string]*ScheduledJob{}
	schedulerMu.Unlock()
	t.Cleanup(func() {
		schedulerMu.Lock()
		scheduledJobs = saved
		schedulerMu.Unlock()
	})
}

func withOnlyHealthChecks(t *testing.T) {
	t.Helper()
	healthMu.Lock()
	saved := healthChecks
	healthChecks = map[string]HealthCheck{}
	healthMu.Unlock()
	t.Cleanup(func() {
		healthMu.Lock()
		healthChecks = saved
		healthMu.Unlock()
	})
}

func withEmptyLogBuffer(t *testing.T) {
	t.Helper()
	logBufferMu.Lock()
	saved := logBuffer
	logBuffer = nil
	logBufferMu.Unlock()
	t.Cleanup(func() {
		logBufferMu.Lock()
		logBuffer = saved
		logBufferMu.Unlock()
	})
}
