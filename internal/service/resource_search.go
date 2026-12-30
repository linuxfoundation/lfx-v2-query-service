// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"bytes"
	"context"
	stderrors "errors"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/linuxfoundation/lfx-v2-query-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-query-service/internal/domain/port"
	"github.com/linuxfoundation/lfx-v2-query-service/pkg/constants"
	"github.com/linuxfoundation/lfx-v2-query-service/pkg/errors"
)

// fgaIdentifierPattern mirrors OpenFGA's tuple-key identifier rule
// (`^[^\s]{1,511}:[^\s]{1,511}$`, enforced by the OpenFGA Read API we call via
// fga-sync's read_tuples RPC). The "user:" type prefix we add is always valid, so
// only the principal needs checking against the id half of that pattern. Some
// Heimdall-issued principals carry a raw Auth0 `username` attribute that contains
// whitespace (a display name, or a stray space before a username-collision
// suffix) and fail OpenFGA's check deterministically on every call (GH-4780).
var fgaIdentifierPattern = regexp.MustCompile(`^\S{1,511}$`)

// ResourceSearcher defines the interface for resource search operations
// This abstraction allows different search implementations (OpenSearch, etc.)
// without the domain layer knowing about specific implementations
type ResourceSearcher interface {
	// QueryResources searches for resources based on the provided criteria
	QueryResources(ctx context.Context, criteria model.SearchCriteria) (*model.SearchResult, error)
	// QueryResourcesHistory reads mutation history with per-event authorization.
	QueryResourcesHistory(ctx context.Context, criteria model.HistoryCriteria) (*model.HistoryResult, error)

	// QueryResourcesCount counts the resources matching the criteria that the
	// caller may see, optionally grouped or reduced to a metric.
	QueryResourcesCount(ctx context.Context, publicCriteria model.SearchCriteria, privateCriteria model.SearchCriteria, aggregation model.CountAggregation) (*model.CountResult, error)

	// QueryMembershipSummary folds the membership records the caller may see
	// into one summary per organization and project.
	QueryMembershipSummary(ctx context.Context, criteria model.MembershipSummaryCriteria) (*model.MembershipSummaryResult, error)

	// IsReady checks if the search service is ready
	IsReady(ctx context.Context) error
}

// Config carries the tunables of the resource search service. Zero values are
// replaced by the defaults in pkg/constants; the constructor validates the
// result.
type Config struct {
	// DisableUnsatisfiableFilterRejection restores zero results without
	// type-level carrier probes. False (including Config{}) enables rejection.
	DisableUnsatisfiableFilterRejection bool
	// AccessCheckTimeout bounds each batched access check sent to fga-sync.
	AccessCheckTimeout time.Duration
	// ReadTuplesTimeout bounds the direct tuple read used by filter_grants=direct.
	ReadTuplesTimeout time.Duration
	// AccessBucketPage is the number of access-key buckets fetched and
	// checked per page of the count walk (1..constants.MaxAccessBucketPage).
	AccessBucketPage int
	// MaxAccessBuckets caps the number of access-key buckets a single count
	// walks before it stops and reports has_more (AccessBucketPage..10000).
	MaxAccessBuckets int
	// MaxSummaryRecords caps the number of membership records a single
	// summary reads before the read stops at the next organization boundary
	// and reports complete: false (1..constants.MaxSummaryRecordCap).
	MaxSummaryRecords int
	// DeniedPageWalk is the number of additional raw pages QueryResources
	// fetches when a page leaves the caller no visible resource (after
	// cel_filter and the access check). Within the walk, "exists but not
	// visible" and "does not exist" are identical ([] with no token); past
	// the limit the empty page keeps its token so paging can continue
	// (1..constants.MaxDeniedPageWalk).
	DeniedPageWalk int
	// CountRequestTimeout bounds the total wall-clock time
	// QueryResourcesCount may spend across every round-trip pair it issues,
	// on top of (not instead of) each individual call's own timeout
	// (1..constants.MaxCountRequestTimeout).
	CountRequestTimeout time.Duration
	// SearchRequestTimeout bounds the total wall-clock time QueryResources
	// may spend across every round-trip it issues, including every raw page
	// fetched by the denied-page walk and every (possibly chunked and
	// retried) access-check batch, on top of (not instead of) each
	// individual call's own timeout (1..constants.MaxSearchRequestTimeout).
	SearchRequestTimeout time.Duration
	// SummaryRequestTimeout bounds the total wall-clock time
	// QueryMembershipSummary may spend across every round-trip it issues,
	// including every raw page it reads and every (possibly chunked and
	// retried) access-check batch, on top of (not instead of) each
	// individual call's own timeout (1..constants.MaxSummaryRequestTimeout).
	SummaryRequestTimeout time.Duration
	// AccessCheckChunkBytes is the soft ceiling on the size of a single
	// batched access-check message sent to fga-sync; larger messages are
	// split into chunks no bigger than this before sending
	// (1..constants.MaxAccessCheckChunkBytes).
	AccessCheckChunkBytes int
	// AccessCheckRetries is the number of retries for a single access-check
	// chunk that fails outright, on top of the initial attempt
	// (0..constants.MaxAccessCheckRetries). Unlike every other field here, a
	// nil pointer, not a zero value, means "unset": withDefaults replaces nil
	// with constants.DefaultAccessCheckRetries, so an explicit 0 is honored
	// and disables retries.
	AccessCheckRetries *int
}

// DefaultConfig returns the configuration used when nothing is set in the
// environment.
func DefaultConfig() Config {
	return Config{
		AccessCheckTimeout:    15 * time.Second,
		ReadTuplesTimeout:     15 * time.Second,
		AccessBucketPage:      constants.DefaultAccessBucketPage,
		MaxAccessBuckets:      constants.DefaultMaxAccessBuckets,
		MaxSummaryRecords:     constants.DefaultMaxSummaryRecords,
		DeniedPageWalk:        constants.DefaultDeniedPageWalk,
		CountRequestTimeout:   constants.DefaultCountRequestTimeout,
		SearchRequestTimeout:  constants.DefaultSearchRequestTimeout,
		SummaryRequestTimeout: constants.DefaultSummaryRequestTimeout,
		AccessCheckChunkBytes: constants.DefaultAccessCheckChunkBytes,
		AccessCheckRetries:    intPtr(constants.DefaultAccessCheckRetries),
	}
}

// intPtr returns a pointer to n, used to populate *int config fields that
// distinguish "unset" (nil) from an explicit zero value.
func intPtr(n int) *int {
	return &n
}

// withDefaults fills zero values from DefaultConfig.
func (c Config) withDefaults() Config {
	defaults := DefaultConfig()
	if c.AccessCheckTimeout == 0 {
		c.AccessCheckTimeout = defaults.AccessCheckTimeout
	}
	if c.ReadTuplesTimeout == 0 {
		c.ReadTuplesTimeout = defaults.ReadTuplesTimeout
	}
	if c.AccessBucketPage == 0 {
		c.AccessBucketPage = defaults.AccessBucketPage
	}
	if c.MaxAccessBuckets == 0 {
		c.MaxAccessBuckets = defaults.MaxAccessBuckets
	}
	if c.MaxSummaryRecords == 0 {
		c.MaxSummaryRecords = defaults.MaxSummaryRecords
	}
	if c.DeniedPageWalk == 0 {
		c.DeniedPageWalk = defaults.DeniedPageWalk
	}
	if c.CountRequestTimeout == 0 {
		c.CountRequestTimeout = defaults.CountRequestTimeout
	}
	if c.SearchRequestTimeout == 0 {
		c.SearchRequestTimeout = defaults.SearchRequestTimeout
	}
	if c.SummaryRequestTimeout == 0 {
		c.SummaryRequestTimeout = defaults.SummaryRequestTimeout
	}
	if c.AccessCheckChunkBytes == 0 {
		c.AccessCheckChunkBytes = defaults.AccessCheckChunkBytes
	}
	if c.AccessCheckRetries == nil {
		c.AccessCheckRetries = defaults.AccessCheckRetries
	}
	return c
}

// Validate reports the first invalid setting.
func (c Config) Validate() error {
	if c.AccessCheckTimeout <= 0 {
		return fmt.Errorf("access check timeout must be positive, got %s", c.AccessCheckTimeout)
	}
	if c.ReadTuplesTimeout <= 0 {
		return fmt.Errorf("read tuples timeout must be positive, got %s", c.ReadTuplesTimeout)
	}
	if c.AccessBucketPage < 1 || c.AccessBucketPage > constants.MaxAccessBucketPage {
		return fmt.Errorf("access bucket page must be between 1 and %d, got %d", constants.MaxAccessBucketPage, c.AccessBucketPage)
	}
	if c.MaxAccessBuckets < c.AccessBucketPage {
		return fmt.Errorf("max access buckets (%d) must be at least the access bucket page (%d)", c.MaxAccessBuckets, c.AccessBucketPage)
	}
	if c.MaxAccessBuckets > constants.MaxCountAccessBuckets {
		return fmt.Errorf("max access buckets must not exceed %d, got %d", constants.MaxCountAccessBuckets, c.MaxAccessBuckets)
	}
	pages := (c.MaxAccessBuckets + c.AccessBucketPage - 1) / c.AccessBucketPage
	if pages > constants.MaxCountAccessPages {
		return fmt.Errorf("max access buckets / access bucket page must not exceed %d pages, got %d (buckets=%d, page=%d)", constants.MaxCountAccessPages, pages, c.MaxAccessBuckets, c.AccessBucketPage)
	}
	if c.MaxSummaryRecords < 1 {
		return fmt.Errorf("max summary records must be positive, got %d", c.MaxSummaryRecords)
	}
	if c.MaxSummaryRecords > constants.MaxSummaryRecordCap {
		return fmt.Errorf("max summary records must not exceed %d, got %d", constants.MaxSummaryRecordCap, c.MaxSummaryRecords)
	}
	if c.DeniedPageWalk < 1 || c.DeniedPageWalk > constants.MaxDeniedPageWalk {
		return fmt.Errorf("denied page walk must be between 1 and %d, got %d", constants.MaxDeniedPageWalk, c.DeniedPageWalk)
	}
	if c.CountRequestTimeout <= 0 || c.CountRequestTimeout > constants.MaxCountRequestTimeout {
		return fmt.Errorf("count request timeout must be between 1ns and %s, got %s", constants.MaxCountRequestTimeout, c.CountRequestTimeout)
	}
	if c.SearchRequestTimeout <= 0 || c.SearchRequestTimeout > constants.MaxSearchRequestTimeout {
		return fmt.Errorf("search request timeout must be between 1ns and %s, got %s", constants.MaxSearchRequestTimeout, c.SearchRequestTimeout)
	}
	if c.SummaryRequestTimeout <= 0 || c.SummaryRequestTimeout > constants.MaxSummaryRequestTimeout {
		return fmt.Errorf("summary request timeout must be between 1ns and %s, got %s", constants.MaxSummaryRequestTimeout, c.SummaryRequestTimeout)
	}
	if c.AccessCheckChunkBytes < 1 || c.AccessCheckChunkBytes > constants.MaxAccessCheckChunkBytes {
		return fmt.Errorf("access check chunk bytes must be between 1 and %d, got %d", constants.MaxAccessCheckChunkBytes, c.AccessCheckChunkBytes)
	}
	if c.AccessCheckRetries == nil {
		return fmt.Errorf("access check retries must be set")
	}
	if *c.AccessCheckRetries < 0 || *c.AccessCheckRetries > constants.MaxAccessCheckRetries {
		return fmt.Errorf("access check retries must be between 0 and %d, got %d", constants.MaxAccessCheckRetries, *c.AccessCheckRetries)
	}
	return nil
}

// ResourceSearch handles resource-related business operations
// It depends on abstractions (interfaces) rather than concrete implementations
type ResourceSearch struct {
	resourceSearcher port.ResourceSearcher
	accessChecker    port.AccessControlChecker
	resourceFilter   port.ResourceFilter
	config           Config
	historyProfiles  *HistoryProfiles
}

// QueryResources performs resource search with business logic validation
func (s *ResourceSearch) QueryResources(ctx context.Context, criteria model.SearchCriteria) (*model.SearchResult, error) {

	slog.DebugContext(ctx, "starting resource search",
		"name", criteria.Name,
		"type", criteria.ResourceType,
		"parent", criteria.Parent,
	)

	// Each round trip this method issues (the raw OpenSearch query and the
	// batched, possibly chunked and retried, access check) has its own
	// timeout, but nothing else bounds the total time across all of them —
	// the denied-page walk can issue many such round trips. Bound the whole
	// handler so a worst-case walk fails fast instead of running unbounded,
	// mirroring QueryResourcesCount's CountRequestTimeout.
	var cancel context.CancelFunc
	ctx, cancel = context.WithTimeout(ctx, s.config.SearchRequestTimeout)
	defer cancel()

	// It seems that Goa v3 does not natively support complex conditional validations
	// like “at least one of these fields must be set"
	if err := s.validateSearchCriteria(criteria); err != nil {
		slog.ErrorContext(ctx, "search criteria validation failed", "error", err)
		return nil, errors.NewValidation(
			"search criteria validation failed",
			err,
		)
	}

	// Grab the principal which was stored into the context by the security handler.
	principal, ok := ctx.Value(constants.PrincipalContextID).(string)
	if !ok {
		// This should not happen; the Auther always sets this or errors.
		return nil, errors.NewValidation("missing principal in context")
	}
	if principal == constants.AnonymousPrincipal {
		// For an anonymous use, we will use the "public:true" OpenSearch term
		// filter, instead of OpenFGA, to filter results for performance.
		slog.DebugContext(ctx, "anonymous user detected, applying public-only filter")
		criteria.PublicOnly = true
		if err := validateAnonymousCriteria(criteria); err != nil {
			return nil, err
		}
	}

	// If filter_grants=direct is requested, resolve the user's direct FGA grants and
	// use them as a pre-query terms filter on object_ref in OpenSearch.
	if criteria.FilterGrants != nil && *criteria.FilterGrants == "direct" {
		if principal == constants.AnonymousPrincipal {
			return nil, errors.NewValidation("filter_grants requires authentication")
		}
		// Validated only on this synchronous ReadTuples path. The same principal also
		// reaches fga-sync via BuildMessage/BuildCountMessage below, but CheckAccess
		// resolves those through a KV cache lookup that treats an unparseable key as a
		// cache miss (deny) rather than erroring loudly -- a malformed principal there
		// degrades silently instead of producing the guaranteed-to-fail round trip this
		// check exists to avoid, so it doesn't need the same fail-fast guard.
		fgaUser := "user:" + principal
		if !fgaIdentifierPattern.MatchString(principal) || len(fgaUser) > 512 {
			// Do not log the principal itself: for the malformed-username accounts this
			// guards against, it can be a real display name (GH-4780) rather than an
			// opaque ID.
			slog.ErrorContext(ctx, "principal is not a valid FGA identifier, skipping direct grant lookup",
				"principal_len", len(principal),
				"principal_has_whitespace", strings.ContainsFunc(principal, unicode.IsSpace),
				"object_type", *criteria.ResourceType,
			)
			return nil, errors.NewValidation("authenticated principal is not a valid FGA identifier")
		}
		objectRefs, errTuples := s.accessChecker.ReadTuples(ctx, fgaUser, *criteria.ResourceType, s.config.ReadTuplesTimeout)
		if errTuples != nil {
			slog.ErrorContext(ctx, "failed to read FGA tuples for filter_grants",
				"error", errTuples,
				"user", principal,
				"object_type", *criteria.ResourceType,
			)
			return nil, fmt.Errorf("failed to read FGA tuples: %w", errTuples)
		}
		if len(objectRefs) == 0 {
			slog.DebugContext(ctx, "no FGA grants found, returning empty result",
				"user", principal,
				"object_type", *criteria.ResourceType,
			)
			return &model.SearchResult{Resources: []model.Resource{}}, nil
		}
		criteria.ObjectRefs = objectRefs
		slog.DebugContext(ctx, "applied FGA grant filter",
			"user", principal,
			"object_type", *criteria.ResourceType,
			"grant_count", len(objectRefs),
		)
	}

	// Log the search operation
	slog.DebugContext(ctx, "validated search criteria, proceeding with search")

	// The page token is derived from the raw OpenSearch page, before the CEL
	// filter and the access check. Returned as-is, a page whose hits were all
	// denied would come back with no resources but a token, while a query
	// matching nothing comes back with neither — letting any authenticated
	// caller learn that a resource they cannot read exists (e.g. probe an
	// organization by its slug tag). So when a page filters down to nothing,
	// keep walking the raw pages server-side until the caller can see
	// something or the result set is exhausted: within the walk, "denied" and
	// "absent" are identical (empty, no token). The walk advances the raw
	// search_after cursor the adapter hands back next to the token
	// (SearchCriteria.SearchAfter is what the OpenSearch query renders; the
	// opaque token is never decoded here). It is bounded: when the walk ends
	// with no visible resource and raw pages remain, the empty page keeps its
	// token so paging can continue — the token then only reveals that further
	// raw matches exist.
	searchResult := &model.SearchResult{}
	pageCriteria := criteria
	for fetched := 1; ; fetched++ {
		result, err := s.resourceSearcher.QueryResources(ctx, pageCriteria)
		if err != nil {
			slog.ErrorContext(ctx, "search operation failed while executing query resources",
				"error", err,
			)
			return nil, fmt.Errorf("search operation failed: %w", err)
		}

		// A later empty page cannot invalidate a query that already had raw
		// matches, and neither can a continuation of one: check only the first
		// page of a fresh query, before CEL or access filtering.
		if fetched == 1 && len(result.Resources) == 0 && criteria.PageToken == nil && criteria.SearchAfter == nil {
			if err := s.checkSatisfiable(ctx, criteria); err != nil {
				return nil, err
			}
		}

		checkedResources, errPage := s.filterAndCheckPage(ctx, principal, pageCriteria, result)
		if errPage != nil {
			return nil, errPage
		}

		searchResult.Resources = checkedResources
		searchResult.PageToken = result.PageToken

		if len(checkedResources) > 0 || result.PageToken == nil {
			break
		}
		if fetched > s.config.DeniedPageWalk {
			slog.WarnContext(ctx, "denied page walk limit reached with no visible resources; returning continuation token",
				"pages_fetched", fetched,
				"limit", s.config.DeniedPageWalk,
			)
			break
		}
		if errCtx := ctx.Err(); errCtx != nil {
			return nil, fmt.Errorf("search operation cancelled during denied page walk: %w", errCtx)
		}
		if result.NextSearchAfter == nil {
			// A token without its cursor cannot be followed; surface it rather
			// than looping on the same page.
			return nil, fmt.Errorf("search result carries a page token without a search_after cursor")
		}
		if pageCriteria.SearchAfter != nil && *pageCriteria.SearchAfter == *result.NextSearchAfter {
			// The cursor must move, or the walk would refetch the same page up
			// to the limit and hand back its token — the oracle this loop closes.
			return nil, fmt.Errorf("search_after cursor did not advance during denied page walk")
		}

		slog.DebugContext(ctx, "page has no visible resources, fetching next raw page",
			"pages_fetched", fetched,
		)
		pageCriteria.SearchAfter = result.NextSearchAfter
		pageCriteria.PageToken = nil
	}

	if principal == constants.AnonymousPrincipal {
		// Set a cache control header for anonymous users.
		cacheControl := constants.AnonymousCacheControlHeader
		searchResult.CacheControl = &cacheControl
	}

	return searchResult, nil
}

// filterAndCheckPage applies the optional CEL filter to one raw page and then
// the access check, returning only the resources the principal may see.
func (s *ResourceSearch) filterAndCheckPage(ctx context.Context, principal string, criteria model.SearchCriteria, result *model.SearchResult) ([]model.Resource, error) {
	// Redact before the CEL filter so an anonymous expression cannot match on
	// the hidden fields either.
	if principal == constants.AnonymousPrincipal {
		result.Resources = redactForAnonymous(result.Resources)
	}

	// Apply CEL filter if provided (before access control to reduce the number of resources to check).
	// Note: applying this filter before access control and pagination can change the effective result set
	// seen by the caller, which may cause pagination tokens (based on the unfiltered set) to skip or miss
	// resources when the CEL expression significantly reduces the results.
	if criteria.CelFilter != nil && *criteria.CelFilter != "" {
		slog.DebugContext(ctx, "applying CEL filter",
			"expression", *criteria.CelFilter,
			"resource_count_before", len(result.Resources),
		)
		filteredResources, errFilter := s.resourceFilter.Filter(ctx, result.Resources, *criteria.CelFilter)
		if errFilter != nil {
			slog.ErrorContext(ctx, "CEL filter failed",
				"error", errFilter,
				"expression", *criteria.CelFilter,
			)
			return nil, fmt.Errorf("filter expression failed: %w", errFilter)
		}
		result.Resources = filteredResources
		slog.DebugContext(ctx, "CEL filter applied",
			"resource_count_after", len(result.Resources),
		)
	}

	slog.DebugContext(ctx, "checking access control for resources",
		"resource_count", len(result.Resources),
	)

	messageCheckAccess := s.BuildMessage(ctx, principal, result)

	// Check access control for the resources if needed
	checkedResources, errCheckAccess := s.CheckAccess(ctx, principal, result.Resources, messageCheckAccess)
	if errCheckAccess != nil {
		slog.ErrorContext(ctx, "access control check failed",
			"error", errCheckAccess,
			"message", string(messageCheckAccess),
		)
		return nil, fmt.Errorf("access control check failed: %w", errCheckAccess)
	}

	slog.DebugContext(ctx, "resource page access check completed",
		"query_count", len(result.Resources),
		"response_after_access_check", len(checkedResources),
	)
	return checkedResources, nil
}

// validateSearchCriteria validates the search criteria according to business rules
func (s *ResourceSearch) validateSearchCriteria(criteria model.SearchCriteria) error {
	// At least one search parameter must be provided
	if criteria.Name == nil && criteria.Parent == nil && criteria.ResourceType == nil && len(criteria.Tags) == 0 && criteria.FilterGrants == nil {
		return fmt.Errorf("at least one search parameter must be provided: name, parent, type, tags, or filter_grants")
	}

	// filter_grants requires type so we can look up grants by object type
	if criteria.FilterGrants != nil && criteria.ResourceType == nil {
		return fmt.Errorf("type is required when filter_grants is set")
	}

	return nil
}

func (s *ResourceSearch) BuildMessage(ctx context.Context, principal string, result *model.SearchResult) []byte {

	// Many resources (e.g. meeting registrants, past-meeting participants) share the
	// same parent AccessCheckObject/AccessCheckRelation by design, so only the emitted
	// check line is deduped here. Classification below (Public / missing fields /
	// NeedCheck) always runs for every resource: CheckAccess independently re-derives
	// each resource's relation key and looks it up, so skipping classification on a
	// "duplicate" would leave NeedCheck at its zero value (false) and cause that
	// resource to be returned unchecked.
	seenKeys := make(map[string]struct{}, len(result.Resources))

	// estimate the size of each line in the access check message
	accessCheckMessage := make([]byte, 0, 80*len(result.Resources))
	for idx := range result.Resources {

		if result.Resources[idx].Public {
			result.Resources[idx].NeedCheck = false
			continue
		}

		if result.Resources[idx].AccessCheckObject == "" || result.Resources[idx].AccessCheckRelation == "" {
			// Unable to perform access check without these fields.
			slog.WarnContext(ctx, "resource missing access control information, skipping",
				"object_ref", result.Resources[idx].ObjectRef,
				"object_type", result.Resources[idx].ObjectType,
				"object_id", result.Resources[idx].ObjectID,
			)
			result.Resources[idx].NeedCheck = true
			continue
		}
		result.Resources[idx].NeedCheck = true

		relationKey := result.Resources[idx].AccessCheckObject + "#" + result.Resources[idx].AccessCheckRelation
		if _, seen := seenKeys[relationKey]; seen {
			// Already emitted a check line for this object#relation pair.
			continue
		}
		seenKeys[relationKey] = struct{}{}

		// make the access check message
		accessCheckMessage = append(accessCheckMessage, result.Resources[idx].AccessCheckObject...)
		accessCheckMessage = append(accessCheckMessage, byte('#'))
		accessCheckMessage = append(accessCheckMessage, result.Resources[idx].AccessCheckRelation...)
		accessCheckMessage = append(accessCheckMessage, []byte("@user:")...)
		accessCheckMessage = append(accessCheckMessage, []byte(principal)...)
		accessCheckMessage = append(accessCheckMessage, '\n')

	}
	return accessCheckMessage
}

// accessCheckResponseOverhead is a conservative per-line budget for how much
// a response line can exceed its request line. fga-sync's actual reply joins
// "<key>\t<true|false>" entries with "\n" and omits the final trailing
// newline, so a chunk of n request lines (each "<object>#<relation>@user:<principal>\n",
// the longer response tag "\tfalse" being 6 bytes) comes back as
// len(request) + 6n - 1 bytes, one byte less than budgeting a flat 6 bytes
// per line. Charging the full 6 bytes per line (rather than accounting for
// that one-byte saving) keeps the projection an overestimate, never an
// underestimate, of the real response size.
const accessCheckResponseOverhead = len("\tfalse")

// accessCheckHardBoundBytes is the nominal wire-size ceiling a single
// chunk's projected response (or its outbound request, whichever is larger)
// must stay under when the connection's actual negotiated max payload is
// unknown. It is constants.MaxAccessCheckChunkBytes, NATS' default max
// payload, less constants.AccessCheckNATSHeaderMargin: max_payload bounds the
// HPUB header block plus data together, and requestWithSpan attaches
// OpenTelemetry trace-context headers to every outbound publish, so the
// reserved margin keeps a chunk sized right at the nominal limit from being
// rejected once those headers are counted.
const accessCheckHardBoundBytes = constants.MaxAccessCheckChunkBytes - constants.AccessCheckNATSHeaderMargin

// effectiveAccessCheckHardBound derives the real hard bound to split and
// clamp against from the connection's actual negotiated NATS max payload
// (port.AccessControlChecker.MaxPayload()). A server can be configured with
// a max_payload below constants.MaxAccessCheckChunkBytes (NATS' own
// 1 MiB default); sizing every chunk against the static nominal bound
// regardless of that would let a chunk's request or projected response fit
// the nominal bound while still exceeding what the connection will actually
// accept, so every publish and retry would deterministically fail. When
// maxPayload is 0 (not yet known, e.g. a connection that hasn't completed
// its handshake), accessCheckHardBoundBytes is used unchanged.
func effectiveAccessCheckHardBound(maxPayload int64) int {
	bound := int64(constants.MaxAccessCheckChunkBytes)
	if maxPayload > 0 && maxPayload < bound {
		bound = maxPayload
	}
	bound -= constants.AccessCheckNATSHeaderMargin
	if bound < 1 {
		bound = 1
	}
	return int(bound)
}

// splitAccessCheckMessage splits an access-check message (newline-terminated
// lines, one check per line) into chunks whose projected worst-case response
// size is no larger than chunkBytes, so a large batch built from a big result
// page stays comfortably under the connection's actual max payload on the
// way back, not just on the way out: each response line is up to
// accessCheckResponseOverhead bytes longer than its request line
// (internal/infrastructure/nats/client.go formats each as
// "<key>\t<true|false>"). A single line whose projected response is larger
// than chunkBytes is kept whole in its own chunk rather than split mid-line,
// but never past hardBound (see effectiveAccessCheckHardBound): a line
// beyond that hard bound is rejected with an error instead of attempted as
// an oversized publish, regardless of how small the configured chunkBytes
// is. chunkBytes itself is clamped to hardBound so a soft budget configured
// right up against constants.MaxAccessCheckChunkBytes can't let a
// multi-line chunk's accumulated projected response exceed the hard bound
// even though no single line in it does.
func splitAccessCheckMessage(message []byte, chunkBytes int, hardBound int) ([][]byte, error) {
	if len(message) == 0 {
		return nil, nil
	}
	switch {
	case chunkBytes <= 0:
		// "Never split": the response-overhead-aware budget below compares
		// against a projected size, not len(message) directly, so 0 cannot
		// stand in for unlimited; use the actual max instead.
		chunkBytes = math.MaxInt
	case chunkBytes > hardBound:
		chunkBytes = hardBound
	}

	var chunks [][]byte
	pos := 0
	chunkStart := 0
	chunkProjected := 0
	for pos < len(message) {
		nextNL := bytes.IndexByte(message[pos:], '\n')
		if nextNL < 0 {
			// Malformed input with no trailing newline: treat the rest as
			// one final line.
			nextNL = len(message) - pos - 1
		}
		lineEnd := pos + nextNL + 1
		lineProjected := (lineEnd - pos) + accessCheckResponseOverhead

		if chunkStart < pos && chunkProjected+lineProjected > chunkBytes {
			// Adding this line would exceed the chunk's projected response
			// budget, and the chunk already holds at least one line: close
			// it here and start a new one at this line.
			chunks = append(chunks, message[chunkStart:pos])
			chunkStart = pos
			chunkProjected = 0
		}

		if lineProjected > hardBound {
			return nil, fmt.Errorf(
				"access check line of %d bytes has a projected response of %d bytes, exceeding the hard limit of %d bytes; refusing to send an oversized request",
				lineEnd-pos, lineProjected, hardBound,
			)
		}

		chunkProjected += lineProjected
		pos = lineEnd
	}
	chunks = append(chunks, message[chunkStart:pos])
	return chunks, nil
}

// sendAccessCheckBatch splits message into chunks bounded by
// config.AccessCheckChunkBytes, sends each chunk (retrying up to
// config.AccessCheckRetries times on failure) and merges the responses.
func (s *ResourceSearch) sendAccessCheckBatch(ctx context.Context, message []byte) (model.AccessCheckResult, error) {
	if len(message) == 0 {
		return model.AccessCheckResult{}, nil
	}

	hardBound := effectiveAccessCheckHardBound(s.accessChecker.MaxPayload())
	chunks, errSplit := splitAccessCheckMessage(message, s.config.AccessCheckChunkBytes, hardBound)
	if errSplit != nil {
		return nil, errSplit
	}

	var responses model.AccessCheckResult

	// A ResourceSearch assembled without going through NewResourceSearch (as
	// some tests do) never ran withDefaults, so AccessCheckRetries may still
	// be nil; fall back to the documented default rather than dereferencing
	// a nil pointer.
	retries := constants.DefaultAccessCheckRetries
	if s.config.AccessCheckRetries != nil {
		retries = *s.config.AccessCheckRetries
	}

	for _, chunk := range chunks {
		chunk = bytes.TrimSuffix(chunk, []byte("\n"))
		if len(chunk) == 0 {
			continue
		}

		var (
			result model.AccessCheckResult
			err    error
		)
		for attempt := 0; attempt <= retries; attempt++ {
			if ctxErr := ctx.Err(); ctxErr != nil {
				err = ctxErr
				break
			}
			result, err = s.accessChecker.CheckAccess(ctx, constants.AccessCheckSubject, chunk, s.config.AccessCheckTimeout)
			if err == nil {
				break
			}
			if stderrors.Is(err, port.ErrAccessCheckPayloadTooLarge) {
				// A chunk that exceeds the connection's negotiated max
				// payload fails the same way on every attempt; retrying
				// cannot fix it, so stop immediately.
				break
			}
			slog.WarnContext(ctx, "access control check chunk failed",
				"attempt", attempt+1,
				"max_attempts", retries+1,
				"error", err,
			)
		}
		if err != nil {
			return nil, fmt.Errorf("access control check failed: %w", err)
		}
		if responses == nil {
			// Common case: a single chunk. Adopt its map directly instead of
			// allocating a second map and copying every entry into it; the
			// chunk's result map is freshly built per call and not held by
			// anything else.
			responses = result
			continue
		}
		for key, value := range result {
			responses[key] = value
		}
	}

	if responses == nil {
		responses = model.AccessCheckResult{}
	}

	return responses, nil
}

func (s *ResourceSearch) CheckAccess(ctx context.Context, principal string, resourceList []model.Resource, accessCheckMessage []byte) ([]model.Resource, error) {

	slog.DebugContext(ctx, "performing access control checks",
		"message", string(accessCheckMessage),
	)

	accessCheckResponses, err := s.sendAccessCheckBatch(ctx, accessCheckMessage)
	if err != nil {
		slog.ErrorContext(ctx, "access control check failed",
			"error", err,
			"message", string(accessCheckMessage),
		)
		return nil, err
	}

	var resources []model.Resource
	// ensuring the original order of resources
	for _, resource := range resourceList {
		addToList := false
		if resource.NeedCheck && resource.AccessCheckObject != "" && resource.AccessCheckRelation != "" {
			relationKey := resource.AccessCheckObject + "#" + resource.AccessCheckRelation + "@user:" + principal
			if allowed, ok := accessCheckResponses[relationKey]; ok && allowed == "true" {
				addToList = true
			}
		}
		if !resource.NeedCheck || addToList {
			resources = append(resources, resource)
		}
	}

	return resources, nil

}

// QueryResourcesCount counts the matching resources the caller may see.
//
// For an anonymous principal the answer is the public /_count alone. For an
// authenticated principal the service additionally walks the private
// resources grouped by access-check key in pages of config.AccessBucketPage
// buckets, access-checks each page in one batched request, and adds the
// document counts of the granted keys. The walk stops at a short page
// (exhaustive) or once config.MaxAccessBuckets buckets have been walked
// (HasMore = true). When aggregation asks for groups or a metric, they are
// computed afterwards over the authorized set only.
func (s *ResourceSearch) QueryResourcesCount(
	ctx context.Context,
	publicCriteria model.SearchCriteria,
	privateCriteria model.SearchCriteria,
	aggregation model.CountAggregation,
) (*model.CountResult, error) {

	slog.DebugContext(ctx, "starting resource count search",
		"group_prefix", aggregation.GroupByPrefix,
		"metric_prefix", aggregation.CardinalityPrefix,
		"group_size", aggregation.GroupBySize,
	)

	// Each round-trip pair (search plus access check) this method issues has
	// its own timeout, but nothing else bounds the total time across all of
	// them for a caller whose private resources span many access-check
	// buckets. Bound the whole handler so a worst-case walk fails fast
	// instead of running unbounded.
	var cancel context.CancelFunc
	ctx, cancel = context.WithTimeout(ctx, s.config.CountRequestTimeout)
	defer cancel()

	// Grab the principal which was stored into the context by the security handler.
	principal, ok := ctx.Value(constants.PrincipalContextID).(string)
	if !ok {
		// This should not happen; the Auther always sets this or errors.
		return nil, errors.NewValidation("missing principal in context")
	}
	if principal == constants.AnonymousPrincipal {
		if err := validateAnonymousCriteria(publicCriteria); err != nil {
			return nil, err
		}
	}

	publicCount, err := s.resourceSearcher.CountPublic(ctx, publicCriteria)
	if err != nil {
		slog.ErrorContext(ctx, "search operation failed while counting public resources",
			"error", err,
		)
		return nil, fmt.Errorf("search operation failed: %w", err)
	}

	result := &model.CountResult{
		Count: publicCount,
	}

	// Anonymous callers see public resources only; no access checks needed.
	aggregation.IncludePublic = true
	if principal == constants.AnonymousPrincipal {
		slog.DebugContext(ctx, "returning anonymous count result",
			"count", result.Count,
		)
		cacheControl := constants.AnonymousCacheControlHeader
		result.CacheControl = &cacheControl
	} else {
		authorizedKeys, privateCount, hasMore, errWalk := s.walkAccessBuckets(ctx, principal, privateCriteria)
		if errWalk != nil {
			return nil, errWalk
		}
		result.Count += int(privateCount)
		result.HasMore = hasMore
		aggregation.AuthorizedKeys = authorizedKeys
	}

	// One check per request so a prefix named by both a filter and an
	// aggregation is probed once; a failed probe keeps the ordinary result.
	check := s.newCarrierCheck(publicCriteria)
	if check != nil && result.Count == 0 && len(aggregation.AuthorizedKeys) == 0 {
		if err := advisory(check.criteria(ctx, publicCriteria)); err != nil {
			return nil, err
		}
	}

	if !aggregation.HasWork() {
		return result, nil
	}

	// Nothing is visible to the caller: no public document matched and no
	// private key was granted. The aggregation would return nothing; skip the
	// round-trip. Completeness still honours has_more.
	if publicCount == 0 && len(aggregation.AuthorizedKeys) == 0 {
		complete := !result.HasMore
		if aggregation.GroupByPrefix != "" {
			result.Groups = []model.CountGroup{}
			result.GroupsComplete = &complete
			var zeroBound uint64
			result.GroupCountErrorUpperBound = &zeroBound
		}
		if aggregation.CardinalityPrefix != "" {
			var zero uint64
			metricComplete := complete
			result.MetricValue = &zero
			result.MetricComplete = &metricComplete
		}
		return s.checkedCount(ctx, check, aggregation, result)
	}

	// The authorized set is public documents plus private documents carrying
	// one of the granted keys. The walk checks the cap only after a full page,
	// so len(AuthorizedKeys) < MaxAccessBuckets + AccessBucketPage <= 11000,
	// below OpenSearch's index.max_terms_count default of 65536. Deployments
	// with a reduced index setting must allow for this whole-page overshoot.
	if aggregation.PageSize == 0 {
		aggregation.PageSize = s.config.AccessBucketPage
	}
	if aggregation.MaxDistinct == 0 {
		aggregation.MaxDistinct = s.config.MaxAccessBuckets
	}
	aggregationResult, err := s.resourceSearcher.AuthorizedAggregation(ctx, publicCriteriaWithoutPublicOnly(publicCriteria), aggregation)
	if err != nil {
		slog.ErrorContext(ctx, "search operation failed while aggregating authorized resources",
			"error", err,
		)
		return nil, fmt.Errorf("search operation failed: %w", err)
	}
	// When the walk stopped at the cap, AuthorizedKeys is a truncated view of
	// what the caller may see, so neither aggregation can claim completeness.
	if aggregation.GroupByPrefix != "" {
		result.Groups = aggregationResult.Groups
		groupsComplete := aggregationResult.GroupsComplete && !result.HasMore
		result.GroupsComplete = &groupsComplete
		bound := aggregationResult.GroupCountErrorUpperBound
		result.GroupCountErrorUpperBound = &bound
	}
	if aggregation.CardinalityPrefix != "" {
		metricValue := aggregationResult.MetricValue
		metricComplete := aggregationResult.MetricComplete && !result.HasMore
		result.MetricValue = &metricValue
		result.MetricComplete = &metricComplete
	}

	return s.checkedCount(ctx, check, aggregation, result)
}

// checkedCount applies the aggregation rule of the unsatisfiable-filter check
// to a finished count: an empty grouping or a zero metric on a prefix the
// type never carries is a 400; anything else returns the result as is.
func (s *ResourceSearch) checkedCount(ctx context.Context, check *carrierCheck, aggregation model.CountAggregation, result *model.CountResult) (*model.CountResult, error) {
	if check == nil {
		return result, nil
	}
	if err := advisory(check.aggregation(ctx, aggregation, result)); err != nil {
		return nil, err
	}
	return result, nil
}

// publicCriteriaWithoutPublicOnly returns the caller's criteria with the
// public/private switches cleared, for queries whose visibility is expressed
// by an explicit authorized-set filter instead.
func publicCriteriaWithoutPublicOnly(criteria model.SearchCriteria) model.SearchCriteria {
	criteria.PublicOnly = false
	criteria.PrivateOnly = false
	return criteria
}

// walkAccessBuckets pages the private resources grouped by access-check key,
// access-checks each page, and returns the granted keys, the number of
// private documents they cover, and whether the walk stopped at the cap.
//
// Stopping rule: a page with fewer buckets than the page size is the last one
// (an after_key on it is ignored). After a full page, if the buckets walked so
// far reach the cap, the walk stops without requesting the next page and
// reports hasMore; pages are never split.
func (s *ResourceSearch) walkAccessBuckets(ctx context.Context, principal string, privateCriteria model.SearchCriteria) ([]string, uint64, bool, error) {
	started := time.Now()
	pageSize := s.config.AccessBucketPage
	maxBuckets := s.config.MaxAccessBuckets

	var (
		authorizedKeys []string
		privateCount   uint64
		walked         int
		after          *string
		hasMore        bool
		pages          int
	)

	for {
		pages++
		page, err := s.resourceSearcher.AccessBuckets(ctx, privateCriteria, model.AccessBucketRequest{
			PageSize: pageSize,
			After:    after,
		})
		if err != nil {
			slog.ErrorContext(ctx, "search operation failed while walking access buckets",
				"error", err,
				"page", pages,
			)
			return nil, 0, false, fmt.Errorf("search operation failed: %w", err)
		}
		slog.DebugContext(ctx, "access bucket page fetched",
			"page", pages,
			"buckets", len(page.Buckets),
		)

		if len(page.Buckets) > 0 {
			message := s.BuildCountMessage(ctx, principal, page.Buckets)
			pageCount, granted, errCheck := s.CheckCountAccess(ctx, principal, page.Buckets, message)
			if errCheck != nil {
				return nil, 0, false, errCheck
			}
			privateCount += pageCount
			authorizedKeys = append(authorizedKeys, granted...)
		}
		walked += len(page.Buckets)

		if len(page.Buckets) < pageSize {
			break
		}
		if walked >= maxBuckets {
			hasMore = true
			break
		}
		if page.AfterKey == nil {
			// A full page that cannot be continued: the count is not known
			// to be exhaustive, so say so rather than stop silently.
			slog.WarnContext(ctx, "access bucket page was full but carried no cursor; reporting has_more",
				"page", pages,
				"buckets", walked,
			)
			hasMore = true
			break
		}
		after = page.AfterKey
	}

	elapsed := time.Since(started)
	if pages > 5 {
		slog.InfoContext(ctx, "access bucket walk exceeded five pages",
			"pages", pages,
			"buckets", walked,
			"authorized_keys", len(authorizedKeys),
			"has_more", hasMore,
			"elapsed", elapsed,
		)
	} else {
		slog.DebugContext(ctx, "access bucket walk completed",
			"pages", pages,
			"buckets", walked,
			"authorized_keys", len(authorizedKeys),
			"has_more", hasMore,
			"elapsed", elapsed,
		)
	}

	return authorizedKeys, privateCount, hasMore, nil
}

// BuildCountMessage renders one access-check line per bucket in the format
// fga-sync expects: "{access_check_query}@user:{principal}\n".
func (s *ResourceSearch) BuildCountMessage(ctx context.Context, principal string, buckets []model.AggregationBucket) []byte {

	// estimate the size of each line in the access check message
	accessCheckMessage := make([]byte, 0, 80*len(buckets))

	for _, bucket := range buckets {
		accessCheckMessage = append(accessCheckMessage, bucket.Key...)
		accessCheckMessage = append(accessCheckMessage, []byte("@user:")...)
		accessCheckMessage = append(accessCheckMessage, []byte(principal)...)
		accessCheckMessage = append(accessCheckMessage, '\n')
	}

	return accessCheckMessage
}

// CheckCountAccess sends one batched access check for the buckets and returns
// the summed document count of the granted buckets plus their keys.
//
// A failed check is a ServiceUnavailable error: the count must never be
// returned as if complete when part of the authorized set is unknown.
func (s *ResourceSearch) CheckCountAccess(ctx context.Context, principal string, buckets []model.AggregationBucket, accessCheckMessage []byte) (uint64, []string, error) {
	slog.DebugContext(ctx, "performing count access control checks", "bucket_count", len(buckets))

	accessCheckResponses, err := s.sendAccessCheckBatch(ctx, accessCheckMessage)
	if err != nil {
		slog.ErrorContext(ctx, "count access control check failed", "error", err, "bucket_count", len(buckets))
		return 0, nil, errors.NewServiceUnavailable("access control check failed", err)
	}
	slog.DebugContext(ctx, "count access check completed", "bucket_count", len(buckets), "response_count", len(accessCheckResponses))

	var count uint64
	granted := make([]string, 0, len(buckets))
	for _, bucket := range buckets {
		// The bucket.Key is the stored access_check_query
		// ("{access_check_object}#{access_check_relation}"); BuildCountMessage
		// appended "@user:" + principal, so the response is keyed the same way.
		accessCheckKey := bucket.Key + "@user:" + principal
		if allowed, ok := accessCheckResponses[accessCheckKey]; ok && allowed == "true" {
			count += bucket.DocCount
			granted = append(granted, bucket.Key)
		}
	}

	return count, granted, nil
}

func (s *ResourceSearch) IsReady(ctx context.Context) error {
	if err := s.resourceSearcher.IsReady(ctx); err != nil {
		return err
	}

	if err := s.accessChecker.IsReady(ctx); err != nil {
		return err
	}

	return nil
}

// NewResourceSearch creates a new ResourceSearch instance. Zero values in
// config are replaced by DefaultConfig; an invalid config is an error.
func NewResourceSearch(resourceSearcher port.ResourceSearcher, accessChecker port.AccessControlChecker, resourceFilter port.ResourceFilter, config Config, options ...ResourceSearchOption) (ResourceSearcher, error) {
	config = config.withDefaults()
	if err := config.Validate(); err != nil {
		return nil, fmt.Errorf("invalid resource search config: %w", err)
	}
	search := &ResourceSearch{
		resourceSearcher: resourceSearcher,
		accessChecker:    accessChecker,
		resourceFilter:   resourceFilter,
		config:           config,
		historyProfiles:  NewHistoryProfiles(nil),
	}
	for _, option := range options {
		option(search)
	}
	return search, nil
}
