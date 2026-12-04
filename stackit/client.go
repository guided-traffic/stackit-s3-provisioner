// Package stackit provides a thin, testable wrapper around the STACKIT Object
// Storage API, scoped to a single service account / project. It exists to prove
// feasibility of the S3 operator: create buckets and verify that one service
// account cannot observe another project's buckets.
package stackit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"sync/atomic"
	"time"

	"github.com/stackitcloud/stackit-sdk-go/core/config"
	"github.com/stackitcloud/stackit-sdk-go/core/oapierror"
	objectstorage "github.com/stackitcloud/stackit-sdk-go/services/objectstorage/v2api"
)

// RegionEU01 is the only region used in v1 (ADR 0005 D2).
const RegionEU01 = "eu01"

// Account is the minimal view of a STACKIT service-account key file we need:
// the project the deployment serves plus the SA identity (for logging). The
// same file is also handed to the SDK for key-flow authentication.
type Account struct {
	ProjectID string
	// ProjectConfigured is true when ProjectID came from configuration rather
	// than from the key's own projectId. A reload applies the same rule the
	// start did, so it has to know which one that was (ADR 0019 D2, D4).
	ProjectConfigured bool
	Issuer            string
	KeyPath           string
	// ValidUntil is the key's own expiry, as the provider stamped it into the
	// file. It is nil when the file carries no validUntil — a real shape, not an
	// error: the provider omits it for some key types, and the operator then
	// simply has nothing to report about this key's lifetime (ADR 0016 D10).
	ValidUntil *time.Time
}

// keyDoc is the part of a service-account key file this operator parses itself.
// The SDK parses the rest (and the RSA material); these three fields are the
// ones no SDK type exposes. projectId is in no SDK model at all: the API used to
// return it as an undocumented extra and keys created since late 2026 lack it,
// so it is optional here and only cross-checked when present (ADR 0005 D1).
type keyDoc struct {
	ProjectID   string     `json:"projectId"`
	ValidUntil  *time.Time `json:"validUntil"`
	Credentials struct {
		Iss string `json:"iss"`
	} `json:"credentials"`
}

// LoadAccount reads a STACKIT SA key JSON file and resolves the project the
// deployment serves. project is the configured project id, or "" to take it
// from the key's own projectId. The RSA private key stays in the file and is
// consumed only by the SDK.
func LoadAccount(keyPath, project string) (Account, error) {
	// keyPath is operator-supplied configuration (CLI flag / env var / mounted
	// Secret path), not attacker-controlled input — directory traversal is not a
	// concern here.
	raw, err := os.ReadFile(keyPath) // #nosec G304
	if err != nil {
		return Account{}, fmt.Errorf("read key file: %w", err)
	}
	return parseAccount(raw, keyPath, project)
}

// parseAccount derives an Account from the raw bytes of a key file. It takes
// bytes rather than a path so that a reload can hash, parse and hand the SDK
// one single read of a file that may be being rewritten underneath it.
//
// project is the project the caller expects, or "" for none. The configured
// project wins; a projectId inside the key is then only a cross-check, and a
// key naming a different project is refused rather than silently re-binding
// the deployment (ADR 0005 D1, D7).
func parseAccount(raw []byte, keyPath, project string) (Account, error) {
	if len(raw) == 0 {
		return Account{}, fmt.Errorf("key file %s is empty", keyPath)
	}
	var doc keyDoc
	if err := json.Unmarshal(raw, &doc); err != nil {
		return Account{}, fmt.Errorf("parse key file %s: %w", keyPath, err)
	}
	configured := project != ""
	switch {
	case project == "" && doc.ProjectID == "":
		return Account{}, fmt.Errorf("key file %s has no projectId field and no project id is configured "+
			"(--stackit-project-id / STACKIT_PROJECT_ID)", keyPath)
	case project == "":
		project = doc.ProjectID
	case doc.ProjectID != "" && doc.ProjectID != project:
		return Account{}, fmt.Errorf("key file %s names project %s, the operator is bound to %s",
			keyPath, doc.ProjectID, project)
	}
	return Account{
		ProjectID:         project,
		ProjectConfigured: configured,
		Issuer:            doc.Credentials.Iss,
		KeyPath:           keyPath,
		ValidUntil:        doc.ValidUntil,
	}, nil
}

// clientState is everything about a Client that the service-account key
// decides: the authenticated API client, the account the key names, the
// connection pool underneath it, and the hash of the bytes it was all built
// from. A reload replaces the whole value at once, so no call can ever observe
// a half-swapped client (ADR 0016 D5).
type clientState struct {
	api     *objectstorage.APIClient
	account Account
	// transport is the pool underneath api, kept so a retired state can be
	// drained. The http.Client is not enough: objectstorage.NewAPIClient
	// replaces its Transport with the key flow's round tripper, and
	// http.Client.CloseIdleConnections forwards to nothing after that.
	transport *retryTransport
	// keyHash is the hex SHA-256 of the key file bytes this state was built
	// from, or "" for a client that was not built from a key file.
	keyHash string
}

// Client wraps the Object Storage API client bound to one service account.
//
// Everything the key decides lives behind state, which a reload replaces
// atomically; everything the install decides — the region, and the endpoint
// override the offline suite uses — is immutable for the life of the process
// (ADR 0016 D5). Every method loads state once on entry and passes it down, so
// a multi-call operation cannot be split across two keys.
type Client struct {
	state  atomic.Pointer[clientState]
	region string
	// endpoint overrides the region-derived API host for every client built
	// here, including the candidate of a reload. Only NewClientWithEndpoint
	// sets it, which is what lets the offline suite drive validate-and-swap
	// against the in-memory fake; in production it is always empty.
	endpoint string

	// serviceReady caches a verified "Object Storage is enabled" answer for the
	// lifetime of the process. Without it EnsureService queries the API once per
	// Bucket per reconcile, which is both pure overhead and a needless exposure
	// to provider blips: the project cannot be un-enabled underneath a running
	// operator without every other call failing too, and a restart re-verifies.
	//
	// A key reload deliberately does NOT clear it: the answer is project-scoped
	// and a reload may not change the project (ADR 0016 D11).
	serviceReady atomic.Bool
}

// newKeyFlowAPIClient builds an Object Storage client authenticated with the
// key flow, from key material already in memory.
//
// The content is passed with config.WithServiceAccountKey and the path is
// deliberately NOT passed alongside it: the SDK short-circuits on a non-empty
// in-memory key, but would fall back to re-reading the path if the content were
// ever empty — a second read of a file that may be mid-rewrite, which is the
// whole thing reading once was meant to avoid.
//
// The supplied http.Client installs retryTransport underneath authentication:
// auth.SetupAuth adopts HTTPClient.Transport as the key flow's inner transport
// (core/auth/auth.go), so API requests are retried with the Authorization header
// the flow already attached.
//
// Token fetches traverse the same transport but are NOT retried: the key flow
// exchanges a signed assertion via POST, and retryTransport repeats only GET and
// HEAD. A token fetch failing during a provider blip therefore fails the whole
// reconcile — which the requeue and the degraded-Ready hold already cover, and
// which is preferable to carving a per-endpoint exception into the rule that no
// write is ever repeated.
func (c *Client) newKeyFlowAPIClient(content []byte) (*objectstorage.APIClient, *retryTransport, error) {
	httpClient, transport := retryingHTTPClient()
	opts := []config.ConfigurationOption{
		config.WithServiceAccountKey(string(content)),
		config.WithHTTPClient(httpClient),
	}
	if c.endpoint != "" {
		opts = append(opts, config.WithEndpoint(c.endpoint))
	}
	api, err := objectstorage.NewAPIClient(opts...)
	if err != nil {
		return nil, nil, err
	}
	return api, transport, nil
}

// NewClient builds an Object Storage client authenticated with the account's SA
// key file.
//
// The account is re-derived from the very bytes the SDK client is built from,
// rather than trusted from acc, so the parsed account, the content hash and the
// live credential can never disagree — the same invariant a reload relies on.
// acc supplies the path and, when it was configured, the project.
func NewClient(acc Account, region string) (*Client, error) {
	c := &Client{region: region}
	raw, hash, err := readKeyFile(acc.KeyPath)
	if err != nil {
		return nil, err
	}
	loaded, err := parseAccount(raw, acc.KeyPath, acc.configuredProject())
	if err != nil {
		return nil, err
	}
	api, transport, err := c.newKeyFlowAPIClient(raw)
	if err != nil {
		return nil, fmt.Errorf("init object storage client for %s: %w", loaded.Issuer, err)
	}
	c.state.Store(&clientState{api: api, account: loaded, transport: transport, keyHash: hash})
	return c, nil
}

// NewClientWithEndpoint builds a client against a custom API base endpoint with
// static token auth. It exists for tests that run against a local in-memory
// fake of the StackIT API; production always uses NewClient (key-flow auth
// against the real endpoint).
//
// It deliberately omits the retrying transport. Tests drive error paths through
// stackitfake.FailNext, which arms a single failure; retrying would consume the
// injection and let the call succeed, quietly turning error-path tests into
// happy-path tests. retryTransport is covered directly in retry_test.go instead.
//
// The endpoint is remembered on the Client, so a candidate built by a reload
// reaches the same fake. That is the only reason the field exists.
func NewClientWithEndpoint(projectID, region, endpoint string) (*Client, error) {
	api, err := objectstorage.NewAPIClient(
		config.WithEndpoint(endpoint),
		config.WithToken("test-token"),
	)
	if err != nil {
		return nil, fmt.Errorf("init object storage client for endpoint %s: %w", endpoint, err)
	}
	c := &Client{region: region, endpoint: endpoint}
	c.state.Store(&clientState{api: api, account: Account{ProjectID: projectID}})
	return c, nil
}

// configuredProject is the project to hand parseAccount as the expectation:
// the configured one, or "" when the project was taken from the key.
func (a Account) configuredProject() string {
	if a.ProjectConfigured {
		return a.ProjectID
	}
	return ""
}

// ProjectID returns the project this client is bound to. A reload may not
// change it (ADR 0016 D4), so it is stable for the life of the process.
func (c *Client) ProjectID() string { return c.state.Load().account.ProjectID }

// Account returns the service account the client is currently authenticated as.
func (c *Client) Account() Account { return c.state.Load().account }

// Region returns the region this client operates in.
func (c *Client) Region() string { return c.region }

// EnsureService makes sure Object Storage is enabled for the project (a
// prerequisite for creating buckets). It is idempotent: if the service is
// already enabled it returns nil without re-enabling, and the verified answer
// is cached for the rest of the process lifetime.
//
// The service is enabled only on the API's definitive "not enabled" answer (a
// structured JSON 404). Any other failure leaves the status unknown and is
// returned as-is, so that a failed read is never escalated into an attempted
// write — see isServiceNotEnabled for why that distinction is load-bearing.
func (c *Client) EnsureService(ctx context.Context) error {
	if c.serviceReady.Load() {
		return nil
	}
	st := c.state.Load()
	_, err := st.api.DefaultAPI.GetServiceStatus(ctx, st.account.ProjectID, c.region).Execute()
	switch {
	case err == nil:
		c.serviceReady.Store(true)
		return nil
	case !isServiceNotEnabled(err):
		return fmt.Errorf("check object storage status in project %s: %w", st.account.ProjectID, err)
	}
	if _, err := st.api.DefaultAPI.EnableService(ctx, st.account.ProjectID, c.region).Execute(); err != nil {
		return fmt.Errorf("enable object storage in project %s: %w", st.account.ProjectID, err)
	}
	// Wait until the service reports ready. Any error is treated as "not ready
	// yet" here, unlike above: the service was just enabled, so errors during
	// propagation are expected and the deadline bounds the wait.
	deadline := time.Now().Add(30 * time.Second)
	for {
		if _, err := st.api.DefaultAPI.GetServiceStatus(ctx, st.account.ProjectID, c.region).Execute(); err == nil {
			c.serviceReady.Store(true)
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("object storage in project %s not ready within timeout", st.account.ProjectID)
		}
		if !sleepCtx(ctx, 2*time.Second) {
			return ctx.Err()
		}
	}
}

// probe makes one cheap authenticated read with the given state. It is what
// proves a candidate key can actually mint a token, which nothing short of a
// real call can (ADR 0016 D3).
//
// It deliberately does not go through EnsureService: that short-circuits on the
// cached serviceReady flag and would return success without making any call at
// all — a probe that proves nothing.
func (c *Client) probe(ctx context.Context, st *clientState) error {
	_, err := st.api.DefaultAPI.GetServiceStatus(ctx, st.account.ProjectID, c.region).Execute()
	return err
}

// CreateBucket creates a bucket in the client's own project.
func (c *Client) CreateBucket(ctx context.Context, name string) error {
	st := c.state.Load()
	if _, err := st.api.DefaultAPI.CreateBucket(ctx, st.account.ProjectID, c.region, name).Execute(); err != nil {
		return fmt.Errorf("create bucket %q in project %s: %w", name, st.account.ProjectID, err)
	}
	return nil
}

// DeleteBucket deletes a bucket from the client's own project. The bucket must
// be empty (STACKIT delete semantics, ADR 0006 D2).
func (c *Client) DeleteBucket(ctx context.Context, name string) error {
	st := c.state.Load()
	if _, err := st.api.DefaultAPI.DeleteBucket(ctx, st.account.ProjectID, c.region, name).Execute(); err != nil {
		return fmt.Errorf("delete bucket %q in project %s: %w", name, st.account.ProjectID, err)
	}
	return nil
}

// ListBucketNames lists bucket names in projectID. The projectID is explicit on
// purpose: passing a foreign project's ID is exactly how cross-project isolation
// is probed — a correctly isolated SA token yields an HTTP error, not data.
func (c *Client) ListBucketNames(ctx context.Context, projectID string) ([]string, error) {
	return c.listBucketNames(ctx, c.state.Load(), projectID)
}

func (c *Client) listBucketNames(ctx context.Context, st *clientState, projectID string) ([]string, error) {
	resp, err := st.api.DefaultAPI.ListBuckets(ctx, projectID, c.region).Execute()
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(resp.GetBuckets()))
	for _, b := range resp.GetBuckets() {
		names = append(names, b.GetName())
	}
	return names, nil
}

// HasBucket reports whether a bucket with the given name is visible to this
// client in projectID.
func (c *Client) HasBucket(ctx context.Context, projectID, name string) (bool, error) {
	return c.hasBucket(ctx, c.state.Load(), projectID, name)
}

func (c *Client) hasBucket(ctx context.Context, st *clientState, projectID, name string) (bool, error) {
	names, err := c.listBucketNames(ctx, st, projectID)
	if err != nil {
		return false, err
	}
	for _, n := range names {
		if n == name {
			return true, nil
		}
	}
	return false, nil
}

// BucketExists reports whether the bucket exists in this client's own project,
// asking the per-bucket control-plane read rather than scanning a project-wide
// listing.
//
// Only the API's own structured JSON 404 counts as "no". Every other failure —
// a transport error, a 5xx, a gateway or WAF page, a 404 with an empty body — is
// returned as an error and therefore stays a failure to reach the provider,
// never a statement about the bucket. The classification lives here rather than
// at the call site so that conflating the two is structurally impossible: a
// caller that acts on absence can only ever have been handed the provider's own
// answer.
//
// This is deliberately not HasBucket. A listing scan answers "not in the list I
// got", which is a weaker statement: ListBuckets takes no pagination parameters
// in the SDK, and the listing is known to lag a create (see WaitBucketVisible).
// That is good enough to decide whether to create a bucket; it is not good
// enough to declare a bucket the operator provisioned to be gone.
func (c *Client) BucketExists(ctx context.Context, name string) (bool, error) {
	st := c.state.Load()
	if _, err := st.api.DefaultAPI.GetBucket(ctx, st.account.ProjectID, c.region, name).Execute(); err != nil {
		if isStructuredNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("get bucket %q in project %s: %w", name, st.account.ProjectID, err)
	}
	return true, nil
}

// WaitBucketVisible polls until name appears in the client's own project listing
// or the timeout elapses (bucket creation may be eventually consistent).
func (c *Client) WaitBucketVisible(ctx context.Context, name string, timeout time.Duration) error {
	st := c.state.Load()
	deadline := time.Now().Add(timeout)
	for {
		ok, err := c.hasBucket(ctx, st, st.account.ProjectID, name)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("bucket %q not visible in project %s within %s", name, st.account.ProjectID, timeout)
		}
		if !sleepCtx(ctx, 2*time.Second) {
			return ctx.Err()
		}
	}
}

// AccessKey is the S3 credential material returned when creating an access key.
// SecretAccessKey is only ever returned at creation time.
type AccessKey struct {
	AccessKeyID     string // S3 access key id (AWS_ACCESS_KEY_ID)
	SecretAccessKey string // S3 secret (AWS_SECRET_ACCESS_KEY)
	KeyID           string // STACKIT-internal id, used to delete the key
}

// CreateCredentialsGroup creates a credentials group ("workload account") and
// returns its id (for management) and urn (used as the bucket-policy principal).
func (c *Client) CreateCredentialsGroup(ctx context.Context, displayName string) (id, urn string, err error) {
	return c.createCredentialsGroup(ctx, c.state.Load(), displayName)
}

func (c *Client) createCredentialsGroup(ctx context.Context, st *clientState, displayName string) (id, urn string, err error) {
	payload := objectstorage.NewCreateCredentialsGroupPayload(displayName)
	resp, err := st.api.DefaultAPI.CreateCredentialsGroup(ctx, st.account.ProjectID, c.region).
		CreateCredentialsGroupPayload(*payload).Execute()
	if err != nil {
		return "", "", fmt.Errorf("create credentials group %q: %w", displayName, err)
	}
	g := resp.GetCredentialsGroup()
	return g.GetCredentialsGroupId(), g.GetUrn(), nil
}

// DeleteCredentialsGroup removes a credentials group (its access keys must be
// deleted first).
func (c *Client) DeleteCredentialsGroup(ctx context.Context, groupID string) error {
	st := c.state.Load()
	if _, err := st.api.DefaultAPI.DeleteCredentialsGroup(ctx, st.account.ProjectID, c.region, groupID).Execute(); err != nil {
		return fmt.Errorf("delete credentials group %s: %w", groupID, err)
	}
	return nil
}

// CreateAccessKey creates an S3 access key inside the given credentials group.
// No expiry is set (ADR 0007 D3).
func (c *Client) CreateAccessKey(ctx context.Context, groupID string) (AccessKey, error) {
	st := c.state.Load()
	resp, err := st.api.DefaultAPI.CreateAccessKey(ctx, st.account.ProjectID, c.region).
		CredentialsGroup(groupID).
		CreateAccessKeyPayload(*objectstorage.NewCreateAccessKeyPayload()).
		Execute()
	if err != nil {
		return AccessKey{}, fmt.Errorf("create access key in group %s: %w", groupID, err)
	}
	return AccessKey{
		AccessKeyID:     resp.GetAccessKey(),
		SecretAccessKey: resp.GetSecretAccessKey(),
		KeyID:           resp.GetKeyId(),
	}, nil
}

// DeleteAccessKey removes an access key. The owning group id is required by the
// API to locate the key.
func (c *Client) DeleteAccessKey(ctx context.Context, groupID, keyID string) error {
	return c.deleteAccessKey(ctx, c.state.Load(), groupID, keyID)
}

func (c *Client) deleteAccessKey(ctx context.Context, st *clientState, groupID, keyID string) error {
	if _, err := st.api.DefaultAPI.DeleteAccessKey(ctx, st.account.ProjectID, c.region, keyID).
		CredentialsGroup(groupID).Execute(); err != nil {
		return fmt.Errorf("delete access key %s (group %s): %w", keyID, groupID, err)
	}
	return nil
}

// CredentialsGroupInfo is a listed credentials group.
type CredentialsGroupInfo struct {
	ID          string
	URN         string
	DisplayName string
}

// FindCredentialsGroupByName looks up a credentials group by its display name.
// Display names are the operator's idempotency handle: a deterministic name per
// Bucket CR lets a reconcile find a group it (or a crashed predecessor) already
// created, instead of creating a duplicate.
func (c *Client) FindCredentialsGroupByName(ctx context.Context, displayName string) (id, urn string, found bool, err error) {
	return c.findCredentialsGroupByName(ctx, c.state.Load(), displayName)
}

func (c *Client) findCredentialsGroupByName(ctx context.Context, st *clientState, displayName string) (id, urn string, found bool, err error) {
	groups, err := c.listCredentialsGroups(ctx, st)
	if err != nil {
		return "", "", false, err
	}
	for _, g := range groups {
		if g.DisplayName == displayName {
			return g.ID, g.URN, true, nil
		}
	}
	return "", "", false, nil
}

// EnsureCredentialsGroup returns the id/urn of the group with the given display
// name, creating it if absent. It is idempotent across reconciles and crashes as
// long as displayName is deterministic for the desired resource.
func (c *Client) EnsureCredentialsGroup(ctx context.Context, displayName string) (id, urn string, err error) {
	// One state for the whole operation: a look-up that missed under the old
	// key must not be answered by a create under a new one.
	st := c.state.Load()
	id, urn, found, err := c.findCredentialsGroupByName(ctx, st, displayName)
	if err != nil {
		return "", "", err
	}
	if found {
		return id, urn, nil
	}
	return c.createCredentialsGroup(ctx, st, displayName)
}

// DeleteAllAccessKeys removes every access key in a credentials group. It is
// used both to drain a group before deletion and to clear stale keys before
// (re)provisioning a fresh key — an access key's secret is only available at
// create time, so a key whose secret was lost is worthless and must be replaced.
// A missing group is treated as already drained.
func (c *Client) DeleteAllAccessKeys(ctx context.Context, groupID string) error {
	// One state for the whole drain: listing under one key and deleting under
	// another would leave keys the list never saw.
	st := c.state.Load()
	ids, err := c.listAccessKeyIDs(ctx, st, groupID)
	if err != nil {
		if StatusCode(err) == 404 {
			return nil
		}
		return err
	}
	for _, id := range ids {
		if err := c.deleteAccessKey(ctx, st, groupID, id); err != nil {
			if StatusCode(err) == 404 {
				continue
			}
			return err
		}
	}
	return nil
}

// ListCredentialsGroups lists the credentials groups in the client's project.
func (c *Client) ListCredentialsGroups(ctx context.Context) ([]CredentialsGroupInfo, error) {
	return c.listCredentialsGroups(ctx, c.state.Load())
}

func (c *Client) listCredentialsGroups(ctx context.Context, st *clientState) ([]CredentialsGroupInfo, error) {
	resp, err := st.api.DefaultAPI.ListCredentialsGroups(ctx, st.account.ProjectID, c.region).Execute()
	if err != nil {
		return nil, fmt.Errorf("list credentials groups: %w", err)
	}
	groups := resp.GetCredentialsGroups()
	out := make([]CredentialsGroupInfo, 0, len(groups))
	for _, g := range groups {
		out = append(out, CredentialsGroupInfo{ID: g.GetCredentialsGroupId(), URN: g.GetUrn(), DisplayName: g.GetDisplayName()})
	}
	return out, nil
}

// ListAccessKeyIDs lists the key ids of a credentials group.
func (c *Client) ListAccessKeyIDs(ctx context.Context, groupID string) ([]string, error) {
	return c.listAccessKeyIDs(ctx, c.state.Load(), groupID)
}

func (c *Client) listAccessKeyIDs(ctx context.Context, st *clientState, groupID string) ([]string, error) {
	resp, err := st.api.DefaultAPI.ListAccessKeys(ctx, st.account.ProjectID, c.region).
		CredentialsGroup(groupID).Execute()
	if err != nil {
		return nil, fmt.Errorf("list access keys (group %s): %w", groupID, err)
	}
	keys := resp.GetAccessKeys()
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k.GetKeyId())
	}
	return out, nil
}

// BucketConnInfo returns the S3 connection details for a bucket: the endpoint
// host (no scheme, no bucket) used to configure an S3 client, and the full
// path-style bucket URL (scheme + host + bucket) written into the workload
// credentials Secret. Both are derived from the bucket's path-style URL rather
// than hardcoded.
func (c *Client) BucketConnInfo(ctx context.Context, name string) (host, pathStyleURL string, err error) {
	st := c.state.Load()
	resp, err := st.api.DefaultAPI.GetBucket(ctx, st.account.ProjectID, c.region, name).Execute()
	if err != nil {
		return "", "", fmt.Errorf("get bucket %q: %w", name, err)
	}
	b := resp.GetBucket()
	raw := b.GetUrlPathStyle()
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "", "", fmt.Errorf("parse bucket path-style url %q: %w", raw, err)
	}
	return u.Host, raw, nil
}

// BucketEndpoint returns the S3 endpoint (scheme + host, no bucket) for a
// bucket, derived from its path-style URL — used to configure an S3 client.
// The scheme is preserved so a plain-HTTP test endpoint works as well.
func (c *Client) BucketEndpoint(ctx context.Context, name string) (string, error) {
	_, raw, err := c.BucketConnInfo(ctx, name)
	if err != nil {
		return "", err
	}
	u, _ := url.Parse(raw) // BucketConnInfo already validated the URL
	return u.Scheme + "://" + u.Host, nil
}

// StatusCode extracts the HTTP status code from a STACKIT API error, or 0 if the
// error is not a STACKIT API error.
func StatusCode(err error) int {
	var apiErr *oapierror.GenericOpenAPIError
	if errors.As(err, &apiErr) {
		return apiErr.GetStatusCode()
	}
	return 0
}

// sleepCtx sleeps for d or until ctx is cancelled. Returns false if cancelled.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
