package mysql

import (
	"encoding/binary"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jonbaldie/database/internal/queryexplanation"
)

// conversation owns one accepted connection from greeting through cleanup.
// Command behaviour remains in the established query and prepared collaborators.
type conversation struct {
	server            *Server
	accepted          net.Conn
	connection        net.Conn
	handshakeDeadline time.Time
	session           *session
	queries           *queryExecutor
	preparation       *preparedPreparation
	execution         *preparedExecution
	preparedLifecycle *preparedLifecycle
	admitted          bool
	connectionID      uint32
	control           *conversationControl
}

type conversationControl struct {
	watch       *statementWatch
	watchMu     sync.Mutex
	revoked     atomic.Bool
	running     atomic.Bool
	activeQuery atomic.Value
}

type pendingCommand struct {
	sequence byte
	payload  []byte
	failure  error
}

type statementWatch struct {
	finished   chan *pendingCommand
	cancelled  chan struct{}
	cancelOnce sync.Once
}

const (
	comQuit             byte = 0x01
	comInitDB           byte = 0x02
	comQuery            byte = 0x03
	comPing             byte = 0x0e
	comStmtPrepare      byte = 0x16
	comStmtExecute      byte = 0x17
	comStmtSendLongData byte = 0x18
	comStmtClose        byte = 0x19
	comStmtReset        byte = 0x1a
	comResetConnection  byte = 0x1f
)

func newConversation(server *Server, connection net.Conn, handshakeDeadline time.Time) *conversation {
	conversation := &conversation{
		server:            server,
		accepted:          connection,
		connection:        connection,
		handshakeDeadline: handshakeDeadline,
		control:           &conversationControl{},
	}
	conversation.control.activeQuery.Store("")
	return conversation
}

func (c *conversation) serve() {
	defer c.close()
	if !c.authenticate() {
		return
	}
	for c.acceptCommand() {
	}
}

func (c *conversation) close() {
	c.server.connections.unregisterConversation(c)
	if c.session != nil {
		_ = rollbackTransaction(c.session)
	}
	if c.preparedLifecycle != nil {
		c.preparedLifecycle.closeAllPrepared()
	}
	_ = c.accepted.Close()
	c.server.connections.unregister(c.accepted, c.admitted)
}

func (c *conversation) authenticate() bool {
	if err := c.connection.SetDeadline(c.handshakeDeadline); err != nil {
		return false
	}
	nonce := makeNonce()
	c.connectionID = c.server.connections.allocateConnectionID()
	if err := writePacket(c.connection, 0, handshake(c.server.config.Version, nonce, c.server.auth.tlsConfig != nil, c.connectionID)); err != nil {
		return false
	}
	authentication, err := c.server.auth.authenticateWithDeadline(c.connection, nonce, c.handshakeDeadline)
	if err != nil {
		reportAuthenticationError(authentication, err)
		return false
	}
	c.connection = authentication.connection
	if !c.server.connections.admitSession() {
		_ = writePacket(c.connection, authentication.nextSequence, errorPacket(1040, "08004", "too many connections"))
		return false
	}
	c.admitted = true
	if !finishAuthentication(c.connection, authentication.nextSequence) {
		return false
	}
	c.session = newSession(c.server, authentication, c.connectionID)
	c.server.connections.registerConversation(c)
	c.queries = newQueryExecutor(c.session)
	c.preparation = &preparedPreparation{c.session}
	c.execution = &preparedExecution{c.session}
	c.preparedLifecycle = &preparedLifecycle{c.session}
	return true
}

func reportAuthenticationError(authentication authenticationResult, err error) {
	if !errors.Is(err, errPacketTooLarge) {
		_ = writePacket(authentication.connection, authentication.nextSequence, mysqlError(err))
	}
}

func finishAuthentication(connection net.Conn, sequence byte) bool {
	if err := writePacket(connection, sequence, okPacket()); err != nil {
		return false
	}
	return connection.SetDeadline(time.Time{}) == nil
}

func newSession(server *Server, authentication authenticationResult, connectionID uint32) *session {
	database := validatedInitialDatabase(server, authentication)
	session := &session{
		server: server, connectionID: connectionID, username: authentication.accountName, database: database,
		initialDB:  database,
		statements: map[uint32]*preparedStatement{}, prepared: preparedCounters{nextStmtID: 1},
	}
	session.resetSessionSettings()
	return session
}

// validatedInitialDatabase returns the database named at authentication
// when it exists for the account. An unknown name leaves the session with
// no default database. Unqualified statements then fail with error 1046
// until the client selects an existing database with USE.
func validatedInitialDatabase(server *Server, authentication authenticationResult) string {
	name := authentication.database
	auth := authenticator{config: server.config}
	if err := auth.databaseExists(authentication.accountName, name); err != nil {
		return ""
	}
	return name
}

func (c *conversation) acceptCommand() bool {
	if c.control.revoked.Load() {
		return false
	}
	watch := c.control.takeWatch()
	idleRead := watch == nil
	if idleRead {
		watch = newStatementWatch(c.connection, c.server.config.MaxAllowedPacket)
	}
	pending := c.server.config.IdleTimeouts.await(c.session, c.connection, watch)
	if pending == nil || (idleRead && !c.server.connections.acceptingWork()) {
		return false
	}
	if pending.failure != nil {
		_ = c.write(pending.sequence, mysqlError(pending.failure))
		return false
	}
	return c.dispatch(pending.sequence, pending.payload)
}

func (c *conversation) dispatch(sequence byte, payload []byte) bool {
	handler, found := c.handlers()[payload[0]]
	if !found {
		return c.write(sequence, errorPacket(1047, "08S01", "unsupported command"))
	}
	return handler(sequence, payload)
}

type commandHandler func(sequence byte, payload []byte) bool

func (c *conversation) handlers() map[byte]commandHandler {
	return map[byte]commandHandler{
		comQuit: c.quit, comInitDB: c.initDatabase, comQuery: c.query, comPing: c.ping,
		comStmtPrepare: c.prepare, comStmtExecute: c.executePrepared, comStmtSendLongData: c.sendLongData,
		comStmtClose: c.closePrepared, comStmtReset: c.resetPrepared, comResetConnection: c.resetConnection,
	}
}

func (c *conversation) quit(byte, []byte) bool { return false }

func (c *conversation) initDatabase(sequence byte, payload []byte) bool {
	name := string(payload[1:])
	if err := c.queries.databaseExists(name); err != nil {
		return c.write(sequence, mysqlError(err))
	}
	c.queries.useDatabase(name)
	return c.write(sequence, okPacket())
}

func (c *conversation) query(sequence byte, payload []byte) bool {
	query := string(payload[1:])
	return c.runStatement(query, func(recorder *queryexplanation.RuntimeMetrics) error {
		return c.queries.writeQueryResult(c.connection, sequence, query, recorder)
	})
}

func (c *conversation) ping(sequence byte, _ []byte) bool { return c.write(sequence, okPacket()) }

func (c *conversation) prepare(sequence byte, payload []byte) bool {
	return c.preparation.prepare(c.connection, sequence, string(payload[1:])) == nil
}

func (c *conversation) executePrepared(sequence byte, payload []byte) bool {
	return c.runStatement("", func(*queryexplanation.RuntimeMetrics) error {
		return c.execution.executePrepared(c.connection, sequence, payload)
	})
}

func (c *conversation) runStatement(query string, run func(*queryexplanation.RuntimeMetrics) error) bool {
	if !c.server.connections.beginStatement() {
		return false
	}
	recorder, finishExplanation := c.recordActiveExplanation(query)
	defer finishExplanation()
	watch := newStatementWatch(c.connection, c.server.config.MaxAllowedPacket)
	c.control.setWatch(watch)
	c.session.statementCancel = watch.cancelled
	config := c.server.config
	config.ResourceLimits = c.session.resourceLimits()
	resources := newStatementResources(c.server.resources, config, watch.cancelled)
	c.session.resources = resources
	defer func() {
		closeStatementResources(resources)
		if c.session.resources == resources {
			c.session.resources = nil
		}
		c.session.statementCancel = nil
	}()
	// Show the statement only once it can be cancelled and a text statement can
	// be explained, and hide it before that state is released, so an observer
	// that sees a text statement active never gets "unknown or inactive
	// connection ID".
	c.control.activeQuery.Store(query)
	defer c.control.activeQuery.Store("")
	c.control.running.Store(true)
	defer c.control.running.Store(false)
	err := run(recorder)
	c.server.connections.endStatement()
	return err == nil && !c.control.revoked.Load()
}

func (c *conversationControl) setWatch(watch *statementWatch) {
	c.watchMu.Lock()
	c.watch = watch
	c.watchMu.Unlock()
}

func (c *conversationControl) takeWatch() *statementWatch {
	c.watchMu.Lock()
	defer c.watchMu.Unlock()
	watch := c.watch
	c.watch = nil
	return watch
}

func (c *conversationControl) cancelStatement() {
	c.watchMu.Lock()
	watch := c.watch
	c.watchMu.Unlock()
	if watch != nil {
		watch.cancelOnce.Do(func() { close(watch.cancelled) })
	}
}

func (c *conversation) recordActiveExplanation(query string) (*queryexplanation.RuntimeMetrics, func()) {
	if c.session == nil {
		return nil, func() {}
	}
	statement, err := normalizeStatement(query)
	if err != nil {
		return nil, func() {}
	}
	started := time.Now()
	planner := textStatementExecutor{session: c.session}
	plan, err := planner.planExplanation(statement.query)
	if err != nil {
		return nil, func() {}
	}
	plan.Timing.PlanningMS = float64(time.Since(started)) / float64(time.Millisecond)
	return c.server.explanations.begin(c.session.connectionID, plan, c.session)
}

func newStatementWatch(connection net.Conn, maximum int64) *statementWatch {
	watch := &statementWatch{
		finished:  make(chan *pendingCommand, 1),
		cancelled: make(chan struct{}),
	}
	go func() {
		pending := readPendingCommand(connection, maximum)
		watch.cancelOnce.Do(func() { close(watch.cancelled) })
		watch.finished <- pending
	}()
	return watch
}

// readPendingCommand reads the next client command. An oversized command
// becomes a failure that the conversation reports before it closes; any other
// read failure or an empty command returns nil.
func readPendingCommand(connection net.Conn, maximum int64) *pendingCommand {
	sequence, payload, err := readPacket(connection, maximum)
	if errors.Is(err, errPacketTooLarge) {
		return &pendingCommand{sequence: sequence + 1, failure: err}
	}
	if err != nil || len(payload) == 0 {
		return nil
	}
	return &pendingCommand{sequence: sequence + 1, payload: payload}
}

func (c *conversation) closePrepared(sequence byte, payload []byte) bool {
	if len(payload) != 5 {
		return c.write(sequence, errorPacket(1210, "HY000", "malformed prepared statement close"))
	}
	c.preparedLifecycle.closePrepared(binary.LittleEndian.Uint32(payload[1:5]))
	return true
}

func (c *conversation) sendLongData(sequence byte, payload []byte) bool {
	if err := c.preparedLifecycle.sendLongData(payload); err != nil {
		return c.write(sequence, mysqlError(err))
	}
	return true
}

func (c *conversation) resetPrepared(sequence byte, payload []byte) bool {
	if err := c.preparedLifecycle.resetPrepared(payload); err != nil {
		return c.write(sequence, mysqlError(err))
	}
	return c.write(sequence, okPacket())
}

func (c *conversation) resetConnection(sequence byte, payload []byte) bool {
	if len(payload) != 1 {
		return c.write(sequence, errorPacket(1210, "HY000", "malformed connection reset"))
	}
	if err := c.preparedLifecycle.resetConnection(); err != nil {
		return c.write(sequence, mysqlError(err))
	}
	return c.write(sequence, okPacket())
}

func (c *conversation) write(sequence byte, payload []byte) bool {
	return writePacket(c.connection, sequence, payload) == nil
}
