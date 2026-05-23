package e2etests

import (
	"compress/zlib"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"testing"
	"time"

	seederserver "github.com/companyzero/bisonrelay/brseeder/server"
	"github.com/companyzero/bisonrelay/client"
	"github.com/companyzero/bisonrelay/client/clientdb"
	"github.com/companyzero/bisonrelay/client/clientintf"
	"github.com/companyzero/bisonrelay/client/resources"
	"github.com/companyzero/bisonrelay/internal/assert"
	"github.com/companyzero/bisonrelay/internal/testutils"
	"github.com/companyzero/bisonrelay/rpc"
	rtdtclient "github.com/companyzero/bisonrelay/rtdt/client"
	rtdtserver "github.com/companyzero/bisonrelay/rtdt/server"
	"github.com/companyzero/bisonrelay/server"
	"github.com/companyzero/bisonrelay/server/settings"
	"github.com/companyzero/bisonrelay/zkidentity"
	"github.com/decred/dcrlnd/lnrpc"
	"github.com/decred/slog"
	"golang.org/x/exp/slices"
	"golang.org/x/text/collate"
)

const (
	defaultChunkSize = 8

	// seederOfflineLimit is the time after which a server with an offline
	// subsystem is considered offline by the test seeder service.
	seederOfflineLimit = 2 * time.Second

	// seederToken is the seeder token used by a test server in the seeder.
	seederToken = "e2etestserver"

	// mockSeederToken is the seeder token used when mocking a server for
	// the seeder.
	mockSeederToken = "e2emockserver"
)

type testScaffoldCfg struct {
	skipNewServer bool
	logScanner    io.Writer
	rootDir       string
	runRtdtServer bool
	runSeeder     bool

	serverMaxMsgSizeVersion rpc.MaxMsgSizeVersion
}

type testConn struct {
	sync.Mutex
	netConn   clientintf.Conn
	failRead  error
	failWrite error
}

// startFailing starts failing Read() and Write() calls with the specified
// errors.
func (tc *testConn) startFailing(readErr, writeErr error) {
	tc.Lock()
	tc.failRead = readErr
	tc.failWrite = writeErr
	tc.Unlock()
}

func (tc *testConn) Read(p []byte) (int, error) {
	tc.Lock()
	err := tc.failRead
	tc.Unlock()
	if err != nil {
		return 0, err
	}
	return tc.netConn.Read(p)
}

func (tc *testConn) Write(p []byte) (int, error) {
	tc.Lock()
	err := tc.failWrite
	tc.Unlock()
	if err != nil {
		return 0, err
	}
	return tc.netConn.Write(p)

}
func (tc *testConn) Close() error {
	return tc.netConn.Close()
}

func (tc *testConn) RemoteAddr() net.Addr {
	return tc.netConn.RemoteAddr()
}

type loggerSubsysIniter func(subsys string) slog.Logger

// clientCfg holds config for an E2E test client.
type clientCfg struct {
	name      string
	logName   string
	rootDir   string
	id        *zkidentity.FullIdentity
	idIniter  func(context.Context) (*zkidentity.FullIdentity, error)
	netDialer func(context.Context) (clientintf.Conn, *tls.ConnectionState, error)
	pcIniter  func(loggerSubsysIniter) clientintf.PaymentClient
	ntfns     *client.NotificationManager
	collator  *collate.Collator

	rtdtRandomStreamHandler rtdtclient.StreamHandler
	rtdtAudioStreamHandler  rtdtclient.StreamHandler

	sendRecvReceipts     bool
	autoSubToPosts       bool
	disableAutoUnsubIdle bool
	disableAutoHandshake bool
	gcInviteExpiration   time.Duration

	recentMediateIDThreshold time.Duration
}

const defaultAutoUnsubIdleUserInterval = 14 * time.Second

type newClientOpt func(*clientCfg)

func withPCIniter(pcIniter func(loggerSubsysIniter) clientintf.PaymentClient) newClientOpt {
	return func(cfg *clientCfg) {
		cfg.pcIniter = pcIniter
	}
}

func withSendRecvReceipts() newClientOpt {
	return func(cfg *clientCfg) {
		cfg.sendRecvReceipts = true
	}
}

func withSimnetEnvDcrlndPayClient(t testing.TB, alt bool) newClientOpt {
	pcIniter := func(logBknd loggerSubsysIniter) clientintf.PaymentClient {
		t.Helper()
		homeDir, err := os.UserHomeDir()
		assert.NilErr(t, err)

		dcrlndDir := filepath.Join(homeDir, "dcrlndsimnetnodes", "dcrlnd2")
		dcrlndAddr := "localhost:20200"
		if alt {
			dcrlndDir = filepath.Join(homeDir, "dcrlndsimnetnodes", "dcrlnd1")
			dcrlndAddr = "localhost:20100"
		}

		pc, err := client.NewDcrlndPaymentClient(context.Background(), client.DcrlnPaymentClientCfg{
			TLSCertPath: filepath.Join(dcrlndDir, "tls.cert"),
			MacaroonPath: filepath.Join(dcrlndDir, "chain", "decred", "simnet",
				"admin.macaroon"),
			Address: dcrlndAddr,
			Log:     logBknd("LNPY"),
		})
		assert.NilErr(t, err)
		return pc
	}
	return withPCIniter(pcIniter)
}

func withNtfns(ntfns *client.NotificationManager) newClientOpt {
	return func(cfg *clientCfg) {
		cfg.ntfns = ntfns
	}
}

func withAutoSubToPosts() newClientOpt {
	return func(cfg *clientCfg) {
		cfg.autoSubToPosts = true
	}
}

func withDisableAutoUnsubIdle() newClientOpt {
	return func(cfg *clientCfg) {
		cfg.disableAutoUnsubIdle = true
	}
}

func withDisableAutoHandshake() newClientOpt {
	return func(cfg *clientCfg) {
		cfg.disableAutoHandshake = true
	}
}

func withCollator(col *collate.Collator) newClientOpt {
	return func(cfg *clientCfg) {
		cfg.collator = col
	}
}

func withID(id *zkidentity.FullIdentity) newClientOpt {
	return func(cfg *clientCfg) {
		cfg.id = id
		cfg.idIniter = func(context.Context) (*zkidentity.FullIdentity, error) {
			c := new(zkidentity.FullIdentity)
			*c = *id
			return c, nil
		}
	}
}

func withGCInviteExpiration(d time.Duration) newClientOpt {
	return func(cfg *clientCfg) {
		cfg.gcInviteExpiration = d
	}
}

func withLogName(s string) newClientOpt {
	return func(cfg *clientCfg) {
		cfg.logName = s
	}
}

func withRTDTRandomStreamHandler(h rtdtclient.StreamHandler) newClientOpt {
	return func(cfg *clientCfg) {
		cfg.rtdtRandomStreamHandler = h
	}
}

func withRTDTAudioStreamHandler(h rtdtclient.StreamHandler) newClientOpt {
	return func(cfg *clientCfg) {
		cfg.rtdtAudioStreamHandler = h
	}
}

func withRecentMediateIDThreshold(d time.Duration) newClientOpt {
	return func(cfg *clientCfg) {
		cfg.recentMediateIDThreshold = d
	}
}

type testClient struct {
	*client.Client
	db      *clientdb.DB
	name    string
	rootDir string
	ctx     context.Context
	cancel  func()
	runC    chan error
	mpc     *testutils.MockPayClient
	nccfg   *clientCfg
	cfg     *client.Config
	log     slog.Logger

	mtx               sync.Mutex
	conn              *testConn
	preventConn       error
	resourcesProvider resources.Provider
}

// modifyHandlers calls f with the mutex held, so that the client handlers can
// be freely modified.
func (tc *testClient) modifyHandlers(f func()) {
	tc.mtx.Lock()
	f()
	tc.mtx.Unlock()
}

// preventFutureConns stops all future conns of this client from succeeding.
//
// Returns the current conn, which can be failed with startFailing().
func (tc *testClient) preventFutureConns(err error) *testConn {
	tc.mtx.Lock()
	tc.preventConn = err
	res := tc.conn
	tc.mtx.Unlock()

	return res
}

// acceptNextGCInvite adds a handler that will accept the next GC invite
// received by the client as long as it is for the specified GC ID. It returns
// a chan that is written to when the invite is accepted.
func (tc *testClient) acceptNextGCInvite(gcID zkidentity.ShortID) chan error {
	c := make(chan error, 1)
	tc.handle(client.OnInvitedToGCNtfn(func(user *client.RemoteUser, iid uint64, invite rpc.RMGroupInvite) {
		if invite.ID != gcID {
			return
		}
		go func() {
			time.Sleep(5 * time.Millisecond)
			c <- tc.AcceptGroupChatInvite(iid)
		}()
	}))
	return c
}

// nextGCUserPartedIs returns a chan that gets written when the client receives
// a GC parted event for the given user.
func (tc *testClient) nextGCUserPartedIs(gcID client.GCID, uid client.UserID, kick bool) chan error {
	c := make(chan error, 1)
	tc.handle(client.OnGCUserPartedNtfn(func(gotGCID client.GCID, gotUID clientintf.UserID, reason string, gotKick bool) {
		var err error
		if gotGCID != gcID {
			err = fmt.Errorf("unexpected GCID: got %s, want %s",
				gotGCID, gcID)
		}
		if err == nil && uid != gotUID {
			err = fmt.Errorf("unexpected UID: got %s, want %s",
				gotUID, uid)
		}
		if err == nil && gotKick != kick {
			err = fmt.Errorf("unexpected kick: got %v, want %v",
				gotKick, kick)

		}

		c <- err
	}))
	return c
}

// handle is syntatic sugar for tc.NotificationManager().Register()
func (tc *testClient) handle(handler client.NotificationHandler) client.NotificationRegistration {
	return tc.NotificationManager().Register(handler)
}

// handleSync is syntatic sugar for tc.NotificationManager().RegisterSync()
func (tc *testClient) handleSync(handler client.NotificationHandler) client.NotificationRegistration {
	return tc.NotificationManager().RegisterSync(handler)
}

// waitTippingSubsysRunning waits until the tipping subsystem is running tipping
// attempts (plus an additional time for its actions to possibly complete).
func (tc *testClient) waitTippingSubsysRunning(extra time.Duration) {
	for {
		_, err := tc.ListRunningTipUserAttempts()
		if err == nil {
			break
		}
		time.Sleep(time.Millisecond * 5)
	}

	// Sleep additional time for actions to start.
	time.Sleep(extra)
}

// testInterface returns a filled unsafe test interface for this client.
func (tc *testClient) testInterface() *testutils.UnsafeTestInterface {
	i := &testutils.UnsafeTestInterface{}
	tc.FillTestInterface(i)
	return i
}

func (tc *testClient) String() string {
	return fmt.Sprintf("%q (%s)", tc.name, tc.PublicID())
}

// testLogLineScanner looks for the regexp on every write to the log and
// collects the matches.
type testLogLineScanner struct {
	mtx   sync.Mutex
	re    regexp.Regexp
	found []string
}

func (scanner *testLogLineScanner) Write(b []byte) (int, error) {
	if scanner.re.Match(b) {
		b := slices.Clone(b)
		scanner.mtx.Lock()
		scanner.found = append(scanner.found, string(b))
		scanner.mtx.Unlock()
	}
	return len(b), nil
}

func (scanner *testLogLineScanner) hasMatches() bool {
	scanner.mtx.Lock()
	res := len(scanner.found) > 0
	scanner.mtx.Unlock()
	return res
}

// testScaffold holds all scaffolding needed to run an E2E test that involves
// an instance of a BR server and client.
type testScaffold struct {
	t        testing.TB
	cfg      testScaffoldCfg
	showLog  bool
	keepLog  bool
	tlb      *testutils.TestLogBackend
	log      slog.Logger
	logFiles []*os.File

	ctx    context.Context
	cancel func()
	wg     sync.WaitGroup

	svr     *server.ZKS
	svrAddr string

	rtsvr          *rtdtserver.Server
	rtsvrAddr      string
	rtsvrPub       *zkidentity.FixedSizeSntrupPublicKey
	rtsvrCookieKey *zkidentity.FixedSizeSymmetricKey

	seeder     *seederserver.Server
	seederAddr string

	lnRpc mockLnrpc
}

func (ts *testScaffold) defaultNewClientCfg(name string) *clientCfg {
	rootDir, err := os.MkdirTemp(ts.cfg.rootDir, "br-client-"+name+"-*")
	assert.NilErr(ts.t, err)
	ts.t.Cleanup(func() {
		if ts.t.Failed() || ts.keepLog {
			ts.t.Logf("%s DB dir: %s", name, rootDir)
		} else {
			os.RemoveAll(rootDir)
		}
	})

	id, err := zkidentity.New(name, name)
	assert.NilErr(ts.t, err)
	return &clientCfg{
		name:    name,
		rootDir: rootDir,
		id:      id,
		pcIniter: func(loggerSubsysIniter) clientintf.PaymentClient {
			return &testutils.MockPayClient{}
		},
		netDialer: clientintf.NetDialer(ts.svrAddr, slog.Disabled),
		idIniter: func(context.Context) (*zkidentity.FullIdentity, error) {
			c := new(zkidentity.FullIdentity)
			*c = *id
			return c, nil
		},

		recentMediateIDThreshold: chooseTimeout(time.Second, 3*time.Second),
	}
}

func (ts *testScaffold) newClientWithCfg(nccfg *clientCfg, opts ...newClientOpt) *testClient {
	ts.t.Helper()

	for _, opt := range opts {
		opt(nccfg)
	}

	name := nccfg.name
	rootDir := nccfg.rootDir

	if name == "" {
		ts.t.Fatal("name cannot be empty")
	}

	logName := nccfg.logName
	if logName == "" {
		logName = name
	}

	logf, err := os.Create(filepath.Join(rootDir, "applog.log"))
	if err != nil {
		ts.t.Fatalf("unable to create log file: %v", err)
	}
	ts.logFiles = append(ts.logFiles, logf)
	logBknd := ts.tlb.NamedSubLogger(logName, logf)
	dbLog := logBknd("FSDB")

	var tc *testClient

	// Intercepting dialer: this allows arbitrarily breaking the connection
	// between the client and server.
	dialer := func(ctx context.Context) (clientintf.Conn, *tls.ConnectionState, error) {
		netConn, tlsState, err := nccfg.netDialer(ctx)
		if err != nil {
			return nil, nil, err
		}
		conn := &testConn{netConn: netConn}
		tc.mtx.Lock()
		err = tc.preventConn
		if err == nil {
			tc.conn = conn
		}
		tc.mtx.Unlock()
		return conn, tlsState, err
	}

	dbCfg := clientdb.Config{
		Root:          rootDir,
		DownloadsRoot: filepath.Join(rootDir, "downloads"),
		Logger:        dbLog,
		ChunkSize:     defaultChunkSize,
	}
	db, err := clientdb.New(dbCfg)
	assert.NilErr(ts.t, err)

	pc := nccfg.pcIniter(logBknd)
	mpc, _ := pc.(*testutils.MockPayClient)

	autoHandshakeInterval := time.Second * 8
	if nccfg.disableAutoHandshake {
		autoHandshakeInterval = 0
	}
	autoUnsubleIdleUsers := defaultAutoUnsubIdleUserInterval
	if nccfg.disableAutoUnsubIdle {
		autoUnsubleIdleUsers = 0
	}

	cfg := client.Config{
		ReconnectDelay: 500 * time.Millisecond,
		Dialer:         dialer,
		CertConfirmer: func(context.Context, *tls.ConnectionState,
			*zkidentity.PublicIdentity) error {
			return nil
		},
		DB:            db,
		LocalIDIniter: nccfg.idIniter,
		Logger:        logBknd,
		PayClient:     pc,
		Notifications: nccfg.ntfns,
		CompressLevel: zlib.NoCompression,
		Collator:      nccfg.collator,

		TipUserRestartDelay:          2 * time.Second,
		TipUserReRequestInvoiceDelay: time.Second,
		TipUserMaxLifetime:           20 * time.Second,
		TipUserPayRetryDelayFactor:   100 * time.Millisecond,

		GCMQUpdtDelay:    100 * time.Millisecond,
		GCMQMaxLifetime:  time.Second,
		GCMQInitialDelay: time.Second,

		GCInviteExpiration: nccfg.gcInviteExpiration,

		RecentMediateIDThreshold:   nccfg.recentMediateIDThreshold,
		UnkxdWarningTimeout:        chooseTimeout(250*time.Millisecond, time.Second),
		MaxAutoKXMediateIDRequests: 3,

		AutoHandshakeInterval:       autoHandshakeInterval,
		AutoRemoveIdleUsersInterval: autoUnsubleIdleUsers,
		SendReceiveReceipts:         nccfg.sendRecvReceipts,
		AutoSubscribeToPosts:        nccfg.autoSubToPosts,

		RTDTRandomStreamHandler: nccfg.rtdtRandomStreamHandler,
		RTDTAudioStreamHandler:  nccfg.rtdtAudioStreamHandler,

		ResourcesProvider: resources.ProviderFunc(func(ctx context.Context,
			uid clientintf.UserID,
			request *rpc.RMFetchResource) (*rpc.RMFetchResourceReply, error) {

			tc.mtx.Lock()
			rp := tc.resourcesProvider
			tc.mtx.Unlock()
			if rp == nil {
				return nil, fmt.Errorf("test client was not setup with resources provider")

			}

			return rp.Fulfill(ctx, uid, request)
		}),
	}
	c, err := client.New(cfg)
	assert.NilErr(ts.t, err)

	ctx, cancel := context.WithCancel(ts.ctx)
	tc = &testClient{
		name:    name,
		Client:  c,
		ctx:     ctx,
		cancel:  cancel,
		rootDir: rootDir,
		runC:    make(chan error, 1),
		db:      db,
		mpc:     mpc,
		cfg:     &cfg,
		nccfg:   nccfg,
		log:     logBknd("TEST"),
	}
	ts.wg.Add(1)
	go func() {
		tc.runC <- c.Run(ctx)
		ts.wg.Done()
	}()

	// Wait until address book is loaded.
	select {
	case <-tc.AddressBookLoaded():
	case <-time.After(5 * time.Second):
		ts.t.Fatalf("Timeout waiting for client db init")
	case err := <-tc.runC:
		ts.t.Fatalf("Error waiting for client to finish db init: %v", err)
	}
	tc.log.Infof("Test client ready for use as instance %p", tc)

	return tc
}

// newClient instantiates a new client that can connect to the scaffold's
// server. This MUST be called only from the main test goroutine.
func (ts *testScaffold) newClient(name string, opts ...newClientOpt) *testClient {
	ts.t.Helper()

	nccfg := ts.defaultNewClientCfg(name)
	return ts.newClientWithCfg(nccfg, opts...)
}

// stopClient stops this client. It can't be used after this.
func (ts *testScaffold) stopClient(tc *testClient) {
	ts.t.Helper()
	time.Sleep(10 * time.Millisecond) // Wait for any final queued ops before stop.
	tc.cancel()
	err := assert.ChanWritten(ts.t, tc.runC)
	assert.ErrorIs(ts.t, err, context.Canceled)
	tc.log.Infof("Test client shut down instance %p", tc)
}

// recreateClient stops the specified client and re-creates it using the same
// database.
func (ts *testScaffold) recreateClient(tc *testClient, opts ...newClientOpt) *testClient {
	ts.t.Helper()

	// Stop existing client.
	ts.stopClient(tc)

	// Recreate client.
	return ts.newClientWithCfg(tc.nccfg, opts...)
}

// recreateStoppedClient recreates a client that was previously stopped. If
// the client was not stopped, results are undefined.
func (ts *testScaffold) recreateStoppedClient(tc *testClient, opts ...newClientOpt) *testClient {
	ts.t.Helper()
	return ts.newClientWithCfg(tc.nccfg, opts...)
}

// kxUsers performs a kx between the two users with an additional gc invite.
// This MUST be called only from the main test goroutine.
func (ts *testScaffold) kxUsersWithInvite(inviter, invitee *testClient, gcID zkidentity.ShortID) {
	ts.t.Helper()
	invite, err := inviter.WriteNewInvite(io.Discard, nil)
	assert.NilErr(ts.t, err)
	assert.NilErr(ts.t, inviter.AddInviteOnKX(invite.InitialRendezvous, gcID))
	errChan := make(chan error, 1)
	go func() { errChan <- invitee.AcceptInvite(invite) }()
	assert.NilErrFromChan(ts.t, errChan)
	assertClientsKXd(ts.t, inviter, invitee)
}

// kxUsers performs a kx between the two users, so that they can communicate
// with each other. This MUST be called only from the main test goroutine.
func (ts *testScaffold) kxUsers(inviter, invitee *testClient) {
	ts.t.Helper()
	invite, err := inviter.WriteNewInvite(io.Discard, nil)
	assert.NilErr(ts.t, err)
	errChan := make(chan error, 1)
	go func() { errChan <- invitee.AcceptInvite(invite) }()
	assert.NilErrFromChan(ts.t, errChan)
	assertClientsKXd(ts.t, inviter, invitee)
}

func (ts *testScaffold) newTestServer() {
	t := ts.t
	t.Helper()

	cfg := settings.New()
	dir, err := os.MkdirTemp(ts.cfg.rootDir, "br-server-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if t.Failed() || ts.keepLog {
			t.Logf("Server data location: %s", dir)
		} else {
			os.RemoveAll(dir)
		}
	})

	cfg.Root = dir
	cfg.RoutedMessages = filepath.Join(dir, settings.ZKSRoutedMessages)
	cfg.LogFile = filepath.Join(dir, "brserver.log")
	cfg.Listen = []string{"127.0.0.1:0"}
	cfg.InitSessTimeout = time.Second
	cfg.DebugLevel = "debug"
	cfg.LogStdOut = ts.tlb
	cfg.MaxMsgSizeVersion = ts.cfg.serverMaxMsgSizeVersion

	if ts.rtsvr != nil {
		cfg.RTDTServerAddr = ts.rtsvrAddr
		cfg.RTDTServerPub = ts.rtsvrPub
		cfg.RTDTCookieKey = ts.rtsvrCookieKey
	}

	if ts.seeder != nil {
		cfg.SeederAddr = ts.seederAddr
		cfg.SeederDisable = false
		cfg.SeederToken = seederToken
		cfg.LNRpcGetInfoMock = ts.lnRpc.GetInfo
		cfg.SeederInsecure = true
		cfg.SeederDryRun = false
	} else {
		cfg.SeederDisable = true
	}

	s, err := server.NewServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ts.svr = s

	// Run the server.
	ts.wg.Add(1)
	go func() {
		ts.svr.Run(ts.ctx)
		ts.wg.Done()
	}()
}

func newTestScaffold(t *testing.T, cfg testScaffoldCfg) *testScaffold {
	logEnv := os.Getenv("BR_E2E_LOG")
	showLog := logEnv == "1" || logEnv == t.Name()

	keepLogEnv := os.Getenv("BR_E2E_KEEPLOG")
	keepLog := keepLogEnv == "1" || keepLogEnv == t.Name()

	if cfg.rootDir == "" {
		rootDir, err := os.MkdirTemp("", "br-e2etest-*")
		assert.NilErr(t, err)
		cfg.rootDir = rootDir
		t.Cleanup(func() {
			if t.Failed() || keepLog {
				t.Logf("Root test dir: %s", rootDir)
			} else {
				os.RemoveAll(rootDir)
			}
		})
	}

	tlb := testutils.NewTestLogBackend(t, testutils.WithShowLog(showLog),
		testutils.WithMiddlewareWriter(cfg.logScanner))
	log := tlb.NamedSubLogger("XXXXXXX", nil)("XXXX")

	ctx, cancel := context.WithCancel(context.Background())

	ts := &testScaffold{
		t:       t,
		tlb:     tlb,
		cfg:     cfg,
		ctx:     ctx,
		cancel:  cancel,
		showLog: showLog,
		keepLog: keepLog,
		log:     log,
	}

	t.Cleanup(func() {
		// Cancel all services running in test.
		cancel()

		// Wait for all services to be done.
		wgDone := make(chan struct{})
		go func() {
			ts.wg.Wait()
			close(wgDone)
		}()
		select {
		case <-wgDone:
		case <-time.After(30 * time.Second):
			t.Error("Test scaffold wg failed to be done in time")
			if !t.Failed() {
				t.Fail()
			}
		}

		// Close all log files.
		for _, f := range ts.logFiles {
			f.Close()
		}
	})

	ts.lnRpc.setGetInfoResponse(&lnrpc.GetInfoResponse{
		Alias:        seederToken,
		ServerActive: true,
	}, nil)

	if cfg.runRtdtServer {
		listener, err := net.ListenUDP("udp", net.UDPAddrFromAddrPort(netip.MustParseAddrPort("127.0.0.1:0")))
		if err != nil {
			ts.t.Fatalf("Unable to listen on UDP: %v", err)
		}
		ts.rtsvrAddr = listener.LocalAddr().String()

		ts.rtsvrCookieKey = zkidentity.NewFixedSizeSymmetricKey()

		logf, err := os.Create(filepath.Join(cfg.rootDir, "rtdtserver.log"))
		if err != nil {
			ts.t.Fatalf("unable to create RTDT log file: %v", err)
		}
		ts.logFiles = append(ts.logFiles, logf)
		logBknd := ts.tlb.NamedSubLogger("rtservr", logf)
		rtLogger := logBknd("RTDT")

		serverPriv, serverPub := zkidentity.NewFixedSizeSntrupKeyPair()
		ts.rtsvr, err = rtdtserver.New(
			rtdtserver.WithLogger(rtLogger),
			rtdtserver.WithIgnoreKernelStats(),
			rtdtserver.WithPrivateKey(serverPriv),
			rtdtserver.WithListeners(listener),
			rtdtserver.WithCookieKey(ts.rtsvrCookieKey, nil),
			rtdtserver.WithLogAndReplyErrors(),
		)
		if err != nil {
			ts.t.Fatalf("Unable to create RTDTServer: %v", err)
		}
		go func() {
			err := ts.rtsvr.Run(ts.ctx)
			if err != nil && !errors.Is(err, context.Canceled) {
				rtLogger.Errorf("RTDT server Run() errored: %v", err)
			}
		}()
		ts.rtsvrPub = serverPub
	}

	if cfg.runSeeder {
		listener, err := net.ListenTCP("tcp", net.TCPAddrFromAddrPort(netip.MustParseAddrPort("127.0.0.1:0")))
		if err != nil {
			ts.t.Fatalf("Unable to listen on UDP: %v", err)
		}
		ts.seederAddr = listener.Addr().String()

		logf, err := os.Create(filepath.Join(cfg.rootDir, "seeder.log"))
		if err != nil {
			ts.t.Fatalf("unable to create RTDT log file: %v", err)
		}
		ts.logFiles = append(ts.logFiles, logf)
		logBknd := ts.tlb.NamedSubLogger("seeder", logf)
		seederLogger := logBknd("SEED")

		ts.seeder, err = seederserver.New(
			seederserver.WithLogger(seederLogger),
			seederserver.WithListeners([]net.Listener{listener}),
			seederserver.WithPromotionTimeLimits(time.Second, seederOfflineLimit),
			seederserver.WithTokens(map[string]struct{}{mockSeederToken: {}, seederToken: {}}),
		)
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			err := ts.seeder.Run(ts.ctx)
			if err != nil && !errors.Is(err, context.Canceled) {
				seederLogger.Errorf("RTDT server Run() errored: %v", err)
			}
		}()
	}

	if !cfg.skipNewServer {
		ts.newTestServer()

		// Figure out the actual server address.
		for i := 0; i <= 100; i++ {
			addrs := ts.svr.BoundAddrs()
			if len(addrs) == 0 {
				if i == 100 {
					ts.t.Fatal("Timeout waiting for server address")
					return ts
				}
				time.Sleep(10 * time.Millisecond)
				continue
			}
			ts.svrAddr = addrs[0].String()
		}
	}

	t.Cleanup(func() { log.Critical("Test cleanup starting") })

	return ts
}
