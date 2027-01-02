//go:build cgo
// +build cgo

/*
Copyright 2025 Ross Golder
*/

package clients

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	xpv1 "github.com/crossplane/crossplane/apis/v2/core/v2"
	"github.com/pkg/errors"

	"github.com/rossigee/provider-libvirt/apis/v1beta1"

	"reflect"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"libvirt.org/go/libvirt"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Note: The go-libvirt library automatically includes storage operations
// as part of the main Libvirt interface. We don't need a separate interface.

const (
	keyURI = "uri"

	// Default controller settings
	DefaultPollInterval            = 60 * time.Second
	DefaultMaxConcurrentReconciles = 10

	// Connection backoff settings
	ConnBackoffInitial    = 5 * time.Second
	ConnBackoffMax        = 5 * time.Minute
	ConnBackoffMultiplier = 2.0

	// error messages
	errNoProviderConfig     = "no providerConfigRef provided"
	errGetProviderConfig    = "cannot get referenced ProviderConfig"
	errTrackUsage           = "cannot track ProviderConfig usage"
	errExtractCredentials   = "cannot extract credentials"
	errUnmarshalCredentials = "cannot unmarshal libvirt credentials as JSON"
	errParseURI             = "cannot parse libvirt URI"
	errConnectLibvirt       = "cannot connect to libvirt"

	// Annotations for connection tracking
	AnnotationLastConnFailure     = "provider-libvirt.crossplane.io/last-connection-failure"
	AnnotationLastConnFailureTime = "provider-libvirt.crossplane.io/last-connection-failure-time"
	AnnotationConnFailureCount    = "provider-libvirt.crossplane.io/connection-failure-count"
)

// LibvirtCredentials represents libvirt connection credentials
type LibvirtCredentials map[string]string

// RetriableError wraps an error to indicate it's transient and should be retried with backoff
type RetriableError struct {
	Err       error
	Backoff   time.Duration
	Retriable bool
}

func (e *RetriableError) Error() string {
	return e.Err.Error()
}

func (e *RetriableError) Unwrap() error {
	return e.Err
}

// LibvirtOperations defines the interface for libvirt operations
type LibvirtOperations interface {
	DomainLookupByName(name string) (*libvirt.Domain, error)
	DomainDefineXML(xml string) (*libvirt.Domain, error)
	DomainGetXMLDesc(d *libvirt.Domain, flags uint32) (string, error)
	DomainCreate(d *libvirt.Domain) error
	DomainSetAutostart(d *libvirt.Domain, autostart int) error
	DomainShutdown(d *libvirt.Domain) error
	DomainDestroy(d *libvirt.Domain) error
	DomainUndefine(d *libvirt.Domain) error
	NetworkLookupByName(name string) (*libvirt.Network, error)
	NetworkDefineXML(xml string) (*libvirt.Network, error)
	NetworkCreate(n *libvirt.Network) error
	NetworkDestroy(n *libvirt.Network) error
	NetworkUndefine(n *libvirt.Network) error
	StoragePoolLookupByName(name string) (*libvirt.StoragePool, error)
	StoragePoolDefineXML(xml string, flags uint32) (*libvirt.StoragePool, error)
	StoragePoolCreate(sp *libvirt.StoragePool, flags uint32) error
	StoragePoolDestroy(sp *libvirt.StoragePool) error
	StoragePoolUndefine(sp *libvirt.StoragePool) error
	StorageVolLookupByPath(path string) (*libvirt.StorageVol, error)
	StorageVolCreateXML(pool *libvirt.StoragePool, xml string, flags uint32) (*libvirt.StorageVol, error)
	StorageVolDelete(vol *libvirt.StorageVol, flags uint32) error
	Close() error
}

// LibvirtClient wraps libvirt CGO connection with additional metadata
type LibvirtClient struct {
	*libvirt.Connect
	uri string
}

// Close releases this client's reference to its pooled connection. The
// underlying libvirt connection stays open for reuse by other callers
// (see acquireConnection) until it has been idle past connIdleTTL.
//
// Previously every caller (every managed resource reconcile, plus the
// ProviderConfig health check every 60s across every configured URI) opened
// a brand new TLS connection via libvirt.NewConnect and closed it via
// Connect.Close() when done. Each caller's own Go-level bookkeeping was
// correct - Close() was always called, and its returned reference count was
// checked - but the sheer churn rate (a full TLS handshake and teardown per
// reconcile) was still driving steady memory growth over time, eventually
// hitting the pod's memory limit every few hours. Reusing connections
// directly reduces that churn rate rather than just closing harder.
func (c *LibvirtClient) Close() error {
	releaseConnection(c.uri)
	return nil
}

// connEntry is a shared, reference-counted libvirt connection cached by URI.
//
// Each entry carries its own lock. The lock is per-URI on purpose: a connect
// to an unreachable hypervisor blocks for the whole TCP connect timeout
// (over two minutes against a blackholed address), and while that connect is
// in flight every other URI must keep working. A single pool-wide lock made
// one dead hypervisor stall the entire provider - every Domain, Volume and
// StoragePool reconcile queued behind the dead host's connect attempt, so the
// provider advanced at one item per connect timeout.
type connEntry struct {
	mu       sync.Mutex
	conn     *libvirt.Connect
	refCount int
	lastUsed time.Time
}

// connIdleTTL is how long a pooled connection may sit with zero references
// before reapIdleConnections closes it.
const connIdleTTL = 5 * time.Minute

// connTimeout bounds how long a single connect attempt may hold its URI's
// entry lock.
//
// libvirt's NewConnect has no timeout of its own: against a blackholed
// address the underlying TCP connect blocks until the kernel gives up
// (tcp_syn_retries), which is over two minutes. Without a bound, one
// unreachable hypervisor holds its entry lock - and its own reconcile
// worker - for that entire time, and the ProviderConfig health check for it
// never reports a failure in any reasonable interval.
//
// A healthy hypervisor on a local network connects in milliseconds, so this
// is generous for a reachable host and only ever trips for an unreachable
// one.
const connTimeout = 30 * time.Second

var (
	// connPoolMu guards the connPool map itself. It is never held across a
	// connect attempt - see connEntry.mu for that - so it is only ever
	// contended for the microseconds a map lookup takes.
	connPoolMu sync.Mutex
	connPool   = map[string]*connEntry{}

	// newLibvirtConnect is the connect call acquireConnection uses. It is a
	// variable so tests can substitute a stub.
	newLibvirtConnect = libvirt.NewConnect
)

// poolEntry returns the pool entry for uri, creating it if it does not exist
// yet. The returned entry's own lock must be held by the caller when its
// fields are read or written.
func poolEntry(uri string) *connEntry {
	connPoolMu.Lock()
	defer connPoolMu.Unlock()

	e, ok := connPool[uri]
	if !ok {
		e = &connEntry{}
		connPool[uri] = e
	}
	return e
}

// lookupEntry returns the pool entry for uri and whether one exists. Unlike
// poolEntry it never creates an entry, so releasing a connection for a URI
// that was never acquired does not leave one behind.
func lookupEntry(uri string) (*connEntry, bool) {
	connPoolMu.Lock()
	defer connPoolMu.Unlock()
	e, ok := connPool[uri]
	return e, ok
}

// acquireConnection returns a shared libvirt connection for uri, reusing a
// cached one if it's still alive, opening a fresh one otherwise. Every
// successful call must be paired with a releaseConnection(uri) call - via
// LibvirtClient.Close() - when the caller is done with it.
//
// Only the entry for uri is locked, so a slow connect to one hypervisor does
// not block reconciles for any other.
func acquireConnection(uri string) (*libvirt.Connect, error) {
	e := poolEntry(uri)

	e.mu.Lock()
	defer e.mu.Unlock()

	if e.conn != nil {
		if alive, err := e.conn.IsAlive(); err == nil && alive {
			e.refCount++
			e.lastUsed = time.Now()
			return e.conn, nil
		}
		// Stale or dead - drop it and fall through to reconnect.
		_, _ = e.conn.Close()
		e.conn = nil
	}

	conn, err := connectWithTimeout(uri, connTimeout)
	if err != nil {
		return nil, err
	}
	e.conn = conn
	e.refCount = 1
	e.lastUsed = time.Now()
	return conn, nil
}

// connectWithTimeout opens a connection to uri, giving up after timeout.
//
// libvirt.NewConnect blocks for the kernel's TCP connect timeout when the
// address is blackholed, and it cannot be cancelled - the C call has no
// deadline parameter. The connect is therefore run on its own goroutine and
// abandoned if it overruns. The abandoned attempt is not leaked: when it
// eventually completes, its connection is closed rather than left open.
//
// The result channel is buffered so the connect goroutine never blocks on
// send, and abandoned is closed exactly once by the timeout branch, so the
// cleanup goroutine always completes.
func connectWithTimeout(uri string, timeout time.Duration) (*libvirt.Connect, error) {
	type result struct {
		conn *libvirt.Connect
		err  error
	}

	res := make(chan result, 1)
	go func() {
		conn, err := newLibvirtConnect(uri)
		res <- result{conn: conn, err: err}
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case r := <-res:
		return r.conn, r.err
	case <-timer.C:
		// The connect overran its budget. Let it finish in the background and
		// close whatever it produced, so a connection that succeeds late is
		// not leaked.
		go func() {
			r := <-res
			if r.conn != nil {
				_, _ = r.conn.Close()
			}
		}()
		return nil, fmt.Errorf("timed out connecting to %s after %s", uri, timeout)
	}
}

// releaseConnection decrements the reference count for uri's pooled
// connection. It does not close the connection immediately - see
// reapIdleConnections.
func releaseConnection(uri string) {
	e, ok := lookupEntry(uri)
	if !ok {
		return
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	if e.refCount > 0 {
		e.refCount--
	}
	e.lastUsed = time.Now()
}

// reapIdleConnections closes and evicts pooled connections that have had
// zero references for longer than connIdleTTL.
func reapIdleConnections() {
	connPoolMu.Lock()
	entries := make(map[string]*connEntry, len(connPool))
	for uri, e := range connPool {
		entries[uri] = e
	}
	connPoolMu.Unlock()

	for uri, e := range entries {
		e.mu.Lock()
		if e.conn != nil && e.refCount <= 0 && time.Since(e.lastUsed) > connIdleTTL {
			_, _ = e.conn.Close()
			e.conn = nil
		}
		evict := e.conn == nil && e.refCount <= 0
		e.mu.Unlock()

		if evict {
			// Drop the entry only if it is still the one in the map and still
			// idle. A concurrent acquire may have reconnected it in between.
			connPoolMu.Lock()
			if cur, ok := connPool[uri]; ok && cur == e {
				delete(connPool, uri)
			}
			connPoolMu.Unlock()
		}
	}
}

// AcquireConnection is the exported form of acquireConnection, for callers
// outside this package (e.g. the ProviderConfig health-check reconciler)
// that need a raw *libvirt.Connect without a full LibvirtClient wrapper.
// Every successful call must be paired with a ReleaseConnection(uri) call.
func AcquireConnection(uri string) (*libvirt.Connect, error) {
	return acquireConnection(uri)
}

// ReleaseConnection is the exported form of releaseConnection.
func ReleaseConnection(uri string) {
	releaseConnection(uri)
}

// StartConnectionReaper periodically closes idle pooled connections until
// ctx is cancelled. Matches sigs.k8s.io/controller-runtime/pkg/manager's
// Runnable signature - register it with mgr.Add(manager.RunnableFunc(...))
// so it starts and stops with the rest of the controller manager.
func StartConnectionReaper(ctx context.Context) error {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			reapIdleConnections()
		}
	}
}

// GetLibvirtClient establishes a connection to libvirt using provider configuration
func GetLibvirtClient(ctx context.Context, kube client.Client, mg resource.Managed) (*LibvirtClient, error) {
	// Get provider config reference from the managed resource's ResourceSpec
	var configRef *xpv1.Reference

	// Use reflection to extract ProviderConfigReference from Spec field
	mgVal := reflect.ValueOf(mg)
	if mgVal.Kind() == reflect.Pointer {
		mgVal = mgVal.Elem()
	}

	specField := mgVal.FieldByName("Spec")
	if specField.IsValid() {
		pcrField := specField.FieldByName("ProviderConfigReference")
		if pcrField.IsValid() {
			// Get the actual pointer value
			if !pcrField.IsNil() {
				pcrVal, ok := pcrField.Interface().(*xpv1.ProviderConfigReference)
				if ok && pcrVal != nil && pcrVal.Name != "" {
					configRef = &xpv1.Reference{Name: pcrVal.Name}
				}
			}
		}
	}

	// Fallback: try interface-based approach
	if configRef == nil {
		if getter, ok := mg.(interface{ GetProviderConfigReference() *xpv1.Reference }); ok {
			configRef = getter.GetProviderConfigReference()
		}
	}

	if configRef == nil {
		return nil, errors.New("CRITICAL: configRef is nil - ProviderConfigReference not extracted from resource")
	}

	// First try to find the ProviderConfig in the managed resource's namespace
	pc := &v1beta1.ProviderConfig{}
	pcNamespace := mg.GetNamespace()
	if pcNamespace == "" {
		pcNamespace = "crossplane-system" // Default for cluster-scoped resources
	}

	// Try three locations in order: resource namespace, crossplane-system, default
	err := kube.Get(ctx, types.NamespacedName{Name: configRef.Name, Namespace: pcNamespace}, pc)
	if err != nil {
		return nil, errors.Wrap(err, "cannot get ProviderConfig")
	}

	// Check if ProviderConfig has recent connection failures - if so, back off
	if shouldBackoffConnection(pc) {
		failureCount := getConnectionFailureCount(pc)
		backoff := GetBackoffDuration(failureCount)
		return nil, &RetriableError{
			Err:       fmt.Errorf("backing off after %d connection failures to %s; retry after %v", failureCount, pc.Name, backoff),
			Backoff:   backoff,
			Retriable: true,
		}
	}

	// ProviderConfigUsage tracking is handled by the controller framework
	// via c.usage.Track(ctx, mg) call in the controller's Connect method

	// Extract credentials
	data, err := resource.CommonCredentialExtractor(ctx, pc.Spec.Credentials.Source, kube, pc.Spec.Credentials.CommonCredentialSelectors)
	if err != nil {
		return nil, errors.Wrap(err, errExtractCredentials)
	}

	creds := map[string]string{}
	if err := json.Unmarshal(data, &creds); err != nil {
		return nil, errors.Wrap(err, errUnmarshalCredentials)
	}

	uri, ok := creds[keyURI]
	if !ok {
		return nil, errors.New("libvirt URI not found in credentials")
	}

	// Acquire a shared connection from the pool, opening a fresh one via
	// CGO/TLS only if none is cached and alive for this URI.
	conn, err := acquireConnection(uri)
	if err != nil {
		// Record this failure in ProviderConfig and return retriable error
		recordConnectionFailure(ctx, kube, pc, err)

		if IsTransientError(err) {
			failureCount := getConnectionFailureCount(pc) + 1
			backoff := GetBackoffDuration(failureCount)
			return nil, &RetriableError{
				Err:       errors.Wrap(err, "transient connection error to libvirt"),
				Backoff:   backoff,
				Retriable: true,
			}
		}
		return nil, errors.Wrap(err, "cannot connect to libvirt")
	}

	// Connection successful - clear failure count
	clearConnectionFailures(ctx, kube, pc)

	return &LibvirtClient{
		Connect: conn,
		uri:     uri,
	}, nil
}

// shouldBackoffConnection checks if we should back off from attempting connection
func shouldBackoffConnection(pc *v1beta1.ProviderConfig) bool {
	if pc.Annotations == nil {
		return false
	}

	// Check if we have a recent failure
	lastFailureTimeStr, ok := pc.Annotations[AnnotationLastConnFailureTime]
	if !ok {
		return false
	}

	lastFailureTime, err := time.Parse(time.RFC3339, lastFailureTimeStr)
	if err != nil {
		return false
	}

	failureCount := getConnectionFailureCount(pc)
	backoffNeeded := GetBackoffDuration(failureCount)
	nextRetryTime := lastFailureTime.Add(backoffNeeded)

	return time.Now().Before(nextRetryTime)
}

// getConnectionFailureCount gets the current failure count from annotations
func getConnectionFailureCount(pc *v1beta1.ProviderConfig) int {
	if pc.Annotations == nil {
		return 0
	}

	countStr, ok := pc.Annotations[AnnotationConnFailureCount]
	if !ok {
		return 0
	}

	count := 0
	_, _ = fmt.Sscanf(countStr, "%d", &count)
	return count
}

// recordConnectionFailure updates the ProviderConfig annotations to track failures
func recordConnectionFailure(ctx context.Context, kube client.Client, pc *v1beta1.ProviderConfig, err error) {
	_ = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		// Reload the ProviderConfig to get the latest version
		latest := &v1beta1.ProviderConfig{}
		if getErr := kube.Get(ctx, client.ObjectKeyFromObject(pc), latest); getErr != nil {
			return getErr
		}

		if latest.Annotations == nil {
			latest.Annotations = make(map[string]string)
		}

		failureCount := getConnectionFailureCount(latest) + 1
		latest.Annotations[AnnotationLastConnFailure] = err.Error()
		latest.Annotations[AnnotationLastConnFailureTime] = time.Now().Format(time.RFC3339)
		latest.Annotations[AnnotationConnFailureCount] = fmt.Sprintf("%d", failureCount)

		return kube.Update(ctx, latest)
	})
}

// clearConnectionFailures resets the connection failure tracking
func clearConnectionFailures(ctx context.Context, kube client.Client, pc *v1beta1.ProviderConfig) {
	_ = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		// Reload the ProviderConfig to get the latest version
		latest := &v1beta1.ProviderConfig{}
		if getErr := kube.Get(ctx, client.ObjectKeyFromObject(pc), latest); getErr != nil {
			return getErr
		}

		if latest.Annotations == nil {
			return nil
		}

		delete(latest.Annotations, AnnotationLastConnFailure)
		delete(latest.Annotations, AnnotationLastConnFailureTime)
		delete(latest.Annotations, AnnotationConnFailureCount)

		return kube.Update(ctx, latest)
	})
}

// NewLibvirtClient creates a new libvirt client from credentials
func NewLibvirtClient(creds LibvirtCredentials) (*LibvirtClient, error) {
	uri, ok := creds[keyURI]
	if !ok {
		return nil, errors.New("libvirt URI not found in credentials")
	}

	// Connect to libvirt using CGO bindings
	// This uses the same connection logic as virsh and handles TLS automatically
	conn, err := libvirt.NewConnect(uri)
	if err != nil {
		return nil, errors.Wrap(err, "cannot connect to libvirt")
	}

	return &LibvirtClient{
		Connect: conn,
		uri:     uri,
	}, nil
}

// GetCredentials extracts credentials from ProviderCredentials
func GetCredentials(ctx context.Context, kube client.Client, source xpv1.CredentialsSource, cs xpv1.CommonCredentialSelectors) (LibvirtCredentials, error) {
	data, err := resource.CommonCredentialExtractor(ctx, source, kube, cs)
	if err != nil {
		return nil, errors.Wrap(err, errExtractCredentials)
	}

	creds := LibvirtCredentials{}
	if err := json.Unmarshal(data, &creds); err != nil {
		return nil, errors.Wrap(err, errUnmarshalCredentials)
	}

	return creds, nil
}

// IsTransientError checks if an error is transient (connectivity, TLS, auth) vs permanent
func IsTransientError(err error) bool {
	if err == nil {
		return false
	}
	errStr := err.Error()
	// Check for transient error patterns: connectivity, TLS, auth, DNS
	return strings.Contains(errStr, "connection refused") ||
		strings.Contains(errStr, "connection reset") ||
		strings.Contains(errStr, "timeout") ||
		strings.Contains(errStr, "i/o timeout") ||
		strings.Contains(errStr, "CA certificate") ||
		strings.Contains(errStr, "certificate") ||
		strings.Contains(errStr, "TLS") ||
		strings.Contains(errStr, "tls") ||
		strings.Contains(errStr, "authentication") ||
		strings.Contains(errStr, "permission denied") ||
		strings.Contains(errStr, "no such file") ||
		strings.Contains(errStr, "does not exist") ||
		strings.Contains(errStr, "name or service not known") ||
		strings.Contains(errStr, "temporary failure")
}

// GetBackoffDuration calculates exponential backoff duration based on failure count
func GetBackoffDuration(failureCount int) time.Duration {
	backoff := ConnBackoffInitial
	for i := 0; i < failureCount && i < 10; i++ {
		backoff = time.Duration(float64(backoff) * ConnBackoffMultiplier)
		if backoff > ConnBackoffMax {
			backoff = ConnBackoffMax
			break
		}
	}
	return backoff
}

// IsNotFound checks if an error indicates a resource was not found
func IsNotFound(err error) bool {
	if err == nil {
		return false
	}
	// Check for common libvirt "not found" error patterns
	errStr := err.Error()
	return strings.Contains(errStr, "not found") ||
		strings.Contains(errStr, "does not exist") ||
		strings.Contains(errStr, "no such") ||
		strings.Contains(errStr, "Domain not found") ||
		strings.Contains(errStr, "Secret not found") ||
		strings.Contains(errStr, "Volume not found") ||
		strings.Contains(errStr, "Network not found") ||
		strings.Contains(errStr, "Pool not found")
}

// UUIDToString converts a libvirt UUID byte array to string format
func UUIDToString(uuid [16]byte) string {
	return fmt.Sprintf("%02x%02x%02x%02x-%02x%02x-%02x%02x-%02x%02x-%02x%02x%02x%02x%02x%02x",
		uuid[0], uuid[1], uuid[2], uuid[3],
		uuid[4], uuid[5],
		uuid[6], uuid[7],
		uuid[8], uuid[9],
		uuid[10], uuid[11], uuid[12], uuid[13], uuid[14], uuid[15])
}

// StringToUUID converts a string UUID to libvirt UUID byte array
func StringToUUID(uuidStr string) ([16]byte, error) {
	var uuid [16]byte

	// Remove hyphens from UUID string
	cleanUUID := strings.ReplaceAll(uuidStr, "-", "")

	if len(cleanUUID) != 32 {
		return uuid, fmt.Errorf("invalid UUID length: expected 32 characters, got %d", len(cleanUUID))
	}

	// Convert hex string to bytes
	for i := 0; i < 16; i++ {
		hexByte := cleanUUID[i*2 : i*2+2]
		val, err := fmt.Sscanf(hexByte, "%02x", &uuid[i])
		if err != nil || val != 1 {
			return uuid, fmt.Errorf("invalid hex in UUID: %s", hexByte)
		}
	}

	return uuid, nil
}

// Note: TLS configuration is now handled automatically by the libvirt CGO bindings
// The library uses standard libvirt configuration paths and environment variables

// Compatibility layer methods to maintain interface compatibility with controllers
// These methods wrap the CGO bindings to match the old go-libvirt interface

// DomainLookupByName looks up a domain by name
func (c *LibvirtClient) DomainLookupByName(name string) (*libvirt.Domain, error) {
	return c.LookupDomainByName(name)
}

// DomainGetState gets the state of a domain
func (c *LibvirtClient) DomainGetState(domain *libvirt.Domain, flags uint32) (libvirt.DomainState, int, error) {
	state, reason, err := domain.GetState()
	return state, reason, err
}

// DomainGetInfo gets information about a domain
func (c *LibvirtClient) DomainGetInfo(domain *libvirt.Domain) (libvirt.DomainState, uint64, uint64, uint16, uint64, error) {
	info, err := domain.GetInfo()
	if err != nil {
		return 0, 0, 0, 0, 0, err
	}
	return info.State, info.MaxMem, info.Memory, uint16(info.NrVirtCpu), info.CpuTime, nil
}

// DomainDefineXML defines a domain from XML
func (c *LibvirtClient) DomainDefineXML(xml string) (*libvirt.Domain, error) {
	return c.Connect.DomainDefineXML(xml)
}

// DomainGetXMLDesc gets a domain's current XML description
func (c *LibvirtClient) DomainGetXMLDesc(domain *libvirt.Domain, flags uint32) (string, error) {
	return domain.GetXMLDesc(libvirt.DomainXMLFlags(flags))
}

// DomainCreate starts a domain
func (c *LibvirtClient) DomainCreate(domain *libvirt.Domain) error {
	return domain.Create()
}

// DomainShutdown gracefully shuts down a domain
func (c *LibvirtClient) DomainShutdown(domain *libvirt.Domain) error {
	return domain.Shutdown()
}

// DomainDestroy forcefully destroys a domain
func (c *LibvirtClient) DomainDestroy(domain *libvirt.Domain) error {
	return domain.Destroy()
}

// DomainUndefine undefines a domain
func (c *LibvirtClient) DomainUndefine(domain *libvirt.Domain) error {
	return domain.Undefine()
}

// DomainManagedSaveRemove removes a domain's managed save image, if any
func (c *LibvirtClient) DomainManagedSaveRemove(domain *libvirt.Domain) error {
	return domain.ManagedSaveRemove(0)
}

// DomainSetAutostart sets domain autostart behavior
func (c *LibvirtClient) DomainSetAutostart(domain *libvirt.Domain, autostart int) error {
	return domain.SetAutostart(autostart != 0)
}

// Network compatibility methods

// NetworkLookupByName looks up a network by name
func (c *LibvirtClient) NetworkLookupByName(name string) (*libvirt.Network, error) {
	return c.LookupNetworkByName(name)
}

// NetworkIsActive checks if a network is active
func (c *LibvirtClient) NetworkIsActive(network *libvirt.Network) (bool, error) {
	return network.IsActive()
}

// NetworkIsPersistent checks if a network is persistent
func (c *LibvirtClient) NetworkIsPersistent(network *libvirt.Network) (bool, error) {
	return network.IsPersistent()
}

// NetworkGetAutostart gets network autostart status
func (c *LibvirtClient) NetworkGetAutostart(network *libvirt.Network) (bool, error) {
	return network.GetAutostart()
}

// NetworkGetXMLDesc gets network XML description
func (c *LibvirtClient) NetworkGetXMLDesc(network *libvirt.Network, flags uint32) (string, error) {
	return network.GetXMLDesc(libvirt.NetworkXMLFlags(flags))
}

// NetworkCreate starts a network
func (c *LibvirtClient) NetworkCreate(network *libvirt.Network) error {
	return network.Create()
}

// NetworkDefineXML defines a network from XML
func (c *LibvirtClient) NetworkDefineXML(xml string) (*libvirt.Network, error) {
	return c.Connect.NetworkDefineXML(xml)
}

// NetworkDestroy forcefully destroys a network
func (c *LibvirtClient) NetworkDestroy(network *libvirt.Network) error {
	return network.Destroy()
}

// NetworkUndefine undefines a network
func (c *LibvirtClient) NetworkUndefine(network *libvirt.Network) error {
	return network.Undefine()
}

// StoragePool compatibility methods

// StoragePoolLookupByName looks up a storage pool by name
func (c *LibvirtClient) StoragePoolLookupByName(name string) (*libvirt.StoragePool, error) {
	return c.LookupStoragePoolByName(name)
}

// StoragePoolIsActive checks if a storage pool is active
func (c *LibvirtClient) StoragePoolIsActive(pool *libvirt.StoragePool) (bool, error) {
	return pool.IsActive()
}

// StoragePoolIsPersistent checks if a storage pool is persistent
func (c *LibvirtClient) StoragePoolIsPersistent(pool *libvirt.StoragePool) (bool, error) {
	return pool.IsPersistent()
}

// StoragePoolGetAutostart gets storage pool autostart status
func (c *LibvirtClient) StoragePoolGetAutostart(pool *libvirt.StoragePool) (bool, error) {
	return pool.GetAutostart()
}

// StoragePoolGetInfo gets storage pool info
func (c *LibvirtClient) StoragePoolGetInfo(pool *libvirt.StoragePool) (*libvirt.StoragePoolInfo, error) {
	return pool.GetInfo()
}

// StoragePoolListAllVolumes lists all volumes in a storage pool
func (c *LibvirtClient) StoragePoolListAllVolumes(pool *libvirt.StoragePool, flags uint32) ([]libvirt.StorageVol, error) {
	return pool.ListAllStorageVolumes(flags)
}

// StoragePoolBuild builds a storage pool
func (c *LibvirtClient) StoragePoolBuild(pool *libvirt.StoragePool, flags uint32) error {
	return pool.Build(libvirt.StoragePoolBuildFlags(flags))
}

// StoragePoolCreate starts a storage pool
func (c *LibvirtClient) StoragePoolCreate(pool *libvirt.StoragePool, flags uint32) error {
	return pool.Create(libvirt.StoragePoolCreateFlags(flags))
}

// StoragePoolDefineXML defines a storage pool from XML
func (c *LibvirtClient) StoragePoolDefineXML(xml string, flags uint32) (*libvirt.StoragePool, error) {
	return c.Connect.StoragePoolDefineXML(xml, libvirt.StoragePoolDefineFlags(flags))
}

// StoragePoolDestroy forcefully destroys a storage pool
func (c *LibvirtClient) StoragePoolDestroy(pool *libvirt.StoragePool) error {
	return pool.Destroy()
}

// StoragePoolUndefine undefines a storage pool
func (c *LibvirtClient) StoragePoolUndefine(pool *libvirt.StoragePool) error {
	return pool.Undefine()
}

// StorageVol compatibility methods

// StorageVolLookupByName looks up a storage volume by name
func (c *LibvirtClient) StorageVolLookupByName(pool *libvirt.StoragePool, name string) (*libvirt.StorageVol, error) {
	return pool.LookupStorageVolByName(name)
}

// StorageVolGetInfo gets storage volume info
func (c *LibvirtClient) StorageVolGetInfo(vol *libvirt.StorageVol) (*libvirt.StorageVolInfo, error) {
	return vol.GetInfo()
}

// StorageVolGetXMLDesc gets storage volume XML description
func (c *LibvirtClient) StorageVolGetXMLDesc(vol *libvirt.StorageVol, flags uint32) (string, error) {
	return vol.GetXMLDesc(flags)
}

// StorageVolCreateXML creates a storage volume from XML
func (c *LibvirtClient) StorageVolCreateXML(pool *libvirt.StoragePool, xml string, flags uint32) (*libvirt.StorageVol, error) {
	return pool.StorageVolCreateXML(xml, libvirt.StorageVolCreateFlags(flags))
}

// StorageVolDelete deletes a storage volume
func (c *LibvirtClient) StorageVolDelete(vol *libvirt.StorageVol, flags uint32) error {
	return vol.Delete(libvirt.StorageVolDeleteFlags(flags))
}

// Secret compatibility methods

// SecretLookupByUUID looks up a secret by UUID
func (c *LibvirtClient) SecretLookupByUUID(uuid string) (*libvirt.Secret, error) {
	uuidBytes, err := StringToUUID(uuid)
	if err != nil {
		return nil, err
	}
	return c.LookupSecretByUUID(uuidBytes[:])
}

// SecretSetValue sets secret value
func (c *LibvirtClient) SecretSetValue(secret *libvirt.Secret, value []byte, flags uint32) error {
	return secret.SetValue(value, flags)
}

// SecretGetValue gets secret value
func (c *LibvirtClient) SecretGetValue(secret *libvirt.Secret, flags uint32) ([]byte, error) {
	return secret.GetValue(flags)
}

// SecretDefineXML defines a secret from XML
func (c *LibvirtClient) SecretDefineXML(xml string, flags uint32) (*libvirt.Secret, error) {
	return c.Connect.SecretDefineXML(xml, libvirt.SecretDefineFlags(flags))
}

// SecretUndefine undefines a secret
func (c *LibvirtClient) SecretUndefine(secret *libvirt.Secret) error {
	return secret.Undefine()
}

// NodeDevice compatibility methods

// NodeDeviceLookupByName looks up a node device by name
// TODO: Implement when libvirt-go supports NodeDevice API
func (c *LibvirtClient) NodeDeviceLookupByName(name string) (libvirt.NodeDevice, error) {
	return libvirt.NodeDevice{}, errors.New("NodeDevice API not implemented in current libvirt-go version")
}

// NodeDeviceGetXMLDesc gets node device XML description
// TODO: Implement when libvirt-go supports NodeDevice API
func (c *LibvirtClient) NodeDeviceGetXMLDesc(name string, flags uint32) (string, error) {
	return "", errors.New("NodeDevice API not implemented in current libvirt-go version")
}

// Additional compatibility methods for missing client functions

// StorageVolCreateXMLFrom creates storage volume from another volume
func (c *LibvirtClient) StorageVolCreateXMLFrom(pool *libvirt.StoragePool, xml string, source *libvirt.StorageVol, flags uint32) (*libvirt.StorageVol, error) {
	return pool.StorageVolCreateXMLFrom(xml, source, libvirt.StorageVolCreateFlags(flags))
}

// ConnectListAllNodeDevices lists all node devices
// TODO: Implement when libvirt-go supports NodeDevice API
func (c *LibvirtClient) ConnectListAllNodeDevices(need int32, flags uint32) ([]libvirt.NodeDevice, uint32, error) {
	return nil, 0, errors.New("NodeDevice API not implemented in current libvirt-go version")
}

// NodeDeviceCreateXML creates a node device from XML
// TODO: Implement when libvirt-go supports NodeDevice API
func (c *LibvirtClient) NodeDeviceCreateXML(xml string, flags uint32) (libvirt.NodeDevice, error) {
	return libvirt.NodeDevice{}, errors.New("NodeDevice API not implemented in current libvirt-go version")
}

// NodeDeviceDefineXML defines a node device from XML
// TODO: Implement when libvirt-go supports NodeDevice API
func (c *LibvirtClient) NodeDeviceDefineXML(xml string, flags uint32) (libvirt.NodeDevice, error) {
	return libvirt.NodeDevice{}, errors.New("NodeDevice API not implemented in current libvirt-go version")
}

// NodeDeviceUndefine undefines a node device
// TODO: Implement when libvirt-go supports NodeDevice API
func (c *LibvirtClient) NodeDeviceUndefine(name string, flags uint32) error {
	return errors.New("NodeDevice API not implemented in current libvirt-go version")
}

// NodeDeviceDetachFlags detaches a node device
// TODO: Implement when libvirt-go supports NodeDevice API
func (c *LibvirtClient) NodeDeviceDetachFlags(name string, driverName string, flags uint32) error {
	return errors.New("NodeDevice API not implemented in current libvirt-go version")
}

// NodeDeviceReAttach reattaches a node device
// TODO: Implement when libvirt-go supports NodeDevice API
func (c *LibvirtClient) NodeDeviceReAttach(name string) error {
	return errors.New("NodeDevice API not implemented in current libvirt-go version")
}

// NodeDeviceSetAutostart sets node device autostart
// TODO: Implement when libvirt-go supports NodeDevice API
func (c *LibvirtClient) NodeDeviceSetAutostart(name string, autostart int32) error {
	return errors.New("NodeDevice API not implemented in current libvirt-go version")
}

// NodeDeviceDestroy destroys a node device
// TODO: Implement when libvirt-go supports NodeDevice API
func (c *LibvirtClient) NodeDeviceDestroy(name string) error {
	return errors.New("NodeDevice API not implemented in current libvirt-go version")
}

// NetworkSetAutostart sets network autostart
func (c *LibvirtClient) NetworkSetAutostart(network *libvirt.Network, autostart bool) error {
	return network.SetAutostart(autostart)
}

// StorageVolResize resizes a storage volume
func (c *LibvirtClient) StorageVolResize(volume *libvirt.StorageVol, capacity uint64, flags libvirt.StorageVolResizeFlags) error {
	return volume.Resize(capacity, flags)
}

// StoragePoolSetAutostart sets storage pool autostart
func (c *LibvirtClient) StoragePoolSetAutostart(pool *libvirt.StoragePool, autostart bool) error {
	return pool.SetAutostart(autostart)
}

// NodeDeviceGetAutostart gets node device autostart setting
// TODO: Implement when libvirt-go supports NodeDevice API
func (c *LibvirtClient) NodeDeviceGetAutostart(name string) (int32, error) {
	return 0, errors.New("NodeDevice API not implemented in current libvirt-go version")
}

// Disconnect closes the libvirt connection
func (c *LibvirtClient) Disconnect() error {
	return c.Close()
}

// ExtractRetriableBackoff extracts backoff duration from RetriableError if present
func ExtractRetriableBackoff(err error) (time.Duration, bool) {
	if err == nil {
		return 0, false
	}

	if retriable, ok := err.(*RetriableError); ok && retriable.Retriable {
		return retriable.Backoff, true
	}

	return 0, false
}
