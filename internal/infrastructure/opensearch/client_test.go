// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package opensearch

import (
	"context"
	stderrors "errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-query-service/pkg/errors"
	"github.com/opensearch-project/opensearch-go/v4"
	"github.com/opensearch-project/opensearch-go/v4/opensearchapi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHTTPClientSearchHistory(t *testing.T) {
	query := []byte(`{"size":1,"query":{"match_all":{}}}`)
	const complete = `{"took":1,"timed_out":false,"_shards":{"total":1,"successful":1,"failed":0},"hits":{"total":{"value":1},"hits":[{"_id":"source:event-1","_source":{"publisher":"source","event_id":"event-1"},"sort":[1794253800000,"source","event-1"]}]}}`

	t.Run("reads private source fields and keeps the three-part cursor", func(t *testing.T) {
		var path, sourceIncludes, rawQuery string
		client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			path, rawQuery = r.URL.Path, r.URL.RawQuery
			sourceIncludes = r.URL.Query().Get("_source_includes")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(complete))
		})
		result, err := client.SearchHistory(context.Background(), "resource-history-v1", query)
		require.NoError(t, err)
		require.Equal(t, "/resource-history-v1/_search", path)
		require.Contains(t, rawQuery, "allow_partial_search_results=false")
		require.ElementsMatch(t, []string{
			"publisher", "event_id", "object_type", "object_id", "action", "occurred_at",
			"resource_revision", "history_check_object", "history_check_relation", "audit.origin", "audit.attribution", "audit.content",
		}, strings.Split(sourceIncludes, ","), "unexpected source field would widen the private history read")
		require.Len(t, result.Hits.Hits, 1)
		require.JSONEq(t, `[1794253800000,"source","event-1"]`, string(result.Hits.Hits[0].Sort))
	})

	for _, tc := range []struct {
		name string
		body string
	}{
		{"failed shard", `{"took":1,"timed_out":false,"_shards":{"total":2,"successful":1,"failed":1},"hits":{"total":{"value":0},"hits":[]}}`},
		{"timed out", `{"took":1,"timed_out":true,"_shards":{"total":1,"successful":1,"failed":0},"hits":{"total":{"value":0},"hits":[]}}`},
		{"missing cursor", `{"took":1,"timed_out":false,"_shards":{"total":1,"successful":1,"failed":0},"hits":{"total":{"value":1},"hits":[{"_source":{"publisher":"source"}}]}}`},
		{"short cursor", `{"took":1,"timed_out":false,"_shards":{"total":1,"successful":1,"failed":0},"hits":{"total":{"value":1},"hits":[{"_source":{"publisher":"source"},"sort":[1794253800000,"source"]}]}}`},
	} {
		t.Run(tc.name+" fails closed", func(t *testing.T) {
			client, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			})
			_, err := client.SearchHistory(context.Background(), "resource-history-v1", query)
			var unavailable errors.ServiceUnavailable
			require.ErrorAs(t, err, &unavailable)
		})
	}

	t.Run("clause limit is a safe validation error", func(t *testing.T) {
		client, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"root_cause":[{"type":"too_many_nested_clauses","reason":"private search input"}],"type":"search_phase_execution_exception","reason":"all shards failed"},"status":400}`))
		})
		_, err := client.SearchHistory(context.Background(), "resource-history-v1", query)
		var validation errors.Validation
		require.ErrorAs(t, err, &validation)
		require.NotContains(t, err.Error(), "private search input")
	})

	t.Run("index permission failure is a privacy-safe 503", func(t *testing.T) {
		client, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"type":"security_exception","reason":"private search input"},"status":403}`))
		})
		_, err := client.SearchHistory(context.Background(), "resource-history-v1", query)
		var unavailable errors.ServiceUnavailable
		require.ErrorAs(t, err, &unavailable)
		require.NotContains(t, err.Error(), "private search input")
	})
}

// newTestClient points an httpClient at an httptest server.
func newTestClient(t *testing.T, handler http.HandlerFunc) (*httpClient, *httptest.Server) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	apiClient, err := opensearchapi.NewClient(opensearchapi.Config{Client: opensearch.Config{Addresses: []string{server.URL}}})
	if err != nil {
		t.Fatalf("opensearchapi.NewClient: %v", err)
	}
	return &httpClient{baseURL: server.URL, client: apiClient}, server
}

func TestNewSearcherAWSSigV4SignsRequests(t *testing.T) {
	// Static credentials from the environment, so the default chain never
	// reads the developer's AWS profile or reaches the network.
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDEXAMPLE")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "secret")
	t.Setenv("AWS_SESSION_TOKEN", "token")
	t.Setenv("AWS_CONFIG_FILE", t.TempDir()+"/config")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", t.TempDir()+"/credentials")
	t.Setenv("AWS_PROFILE", "")

	var gotAuth, gotToken, gotHash string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotToken = r.Header.Get("X-Amz-Security-Token")
		gotHash = r.Header.Get("X-Amz-Content-Sha256")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"took":1,"timed_out":false,"_shards":{"total":1,"successful":1,"failed":0},"hits":{"total":{"value":0}},"aggregations":{}}`))
	}))
	t.Cleanup(server.Close)

	searcher, err := NewSearcher(context.Background(), Config{
		URL:       server.URL,
		Index:     "resources",
		AWSSigV4:  true,
		AWSRegion: "us-west-2",
	})
	require.NoError(t, err)

	client := searcher.(*OpenSearchSearcher).client.(*httpClient)
	_, err = client.AggregationSearch(context.Background(), "resources", []byte(`{"size":0}`))
	require.NoError(t, err)

	assert.True(t, strings.HasPrefix(gotAuth, "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/"), gotAuth)
	assert.Contains(t, gotAuth, "/us-west-2/es/aws4_request")
	assert.Equal(t, "token", gotToken)
	assert.NotEmpty(t, gotHash)
}

func TestHTTPClientAggregationSearch(t *testing.T) {
	t.Run("returns the raw aggregations and refuses partial results", func(t *testing.T) {
		var gotQuery string
		client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			gotQuery = r.URL.RawQuery
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"took":1,"timed_out":false,"_shards":{"total":1,"successful":1,"failed":0},"hits":{"total":{"value":0}},"aggregations":{"access_keys":{"buckets":[]}}}`))
		})
		raw, err := client.AggregationSearch(context.Background(), "resources", []byte(`{"size":0}`))
		assert.NoError(t, err)
		assert.JSONEq(t, `{"access_keys":{"buckets":[]}}`, string(raw))
		assert.Contains(t, gotQuery, "allow_partial_search_results=false")
	})

	t.Run("a failed shard is service unavailable, not a smaller answer", func(t *testing.T) {
		client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"took":1,"timed_out":false,"_shards":{"total":2,"successful":1,"failed":1,"failures":[{"shard":1,"reason":{"type":"circuit_breaking_exception"}}]},"hits":{"total":{"value":0}},"aggregations":{"access_keys":{"buckets":[]}}}`))
		})
		_, err := client.AggregationSearch(context.Background(), "resources", []byte(`{"size":0}`))
		var unavailable errors.ServiceUnavailable
		assert.True(t, stderrors.As(err, &unavailable), "got %v", err)
	})

	t.Run("a timed out search is service unavailable", func(t *testing.T) {
		client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"took":1,"timed_out":true,"_shards":{"total":1,"successful":1,"failed":0},"hits":{"total":{"value":0}},"aggregations":{}}`))
		})
		_, err := client.AggregationSearch(context.Background(), "resources", []byte(`{"size":0}`))
		var unavailable errors.ServiceUnavailable
		assert.True(t, stderrors.As(err, &unavailable), "got %v", err)
	})

	t.Run("an aggregation OpenSearch refused to answer whole is service unavailable", func(t *testing.T) {
		client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"root_cause":[],"type":"search_phase_execution_exception","reason":"Partial shards failure","phase":"query","grouped":true},"status":503}`))
		})
		_, err := client.AggregationSearch(context.Background(), "resources", []byte(`{"size":0}`))
		var unavailable errors.ServiceUnavailable
		assert.True(t, stderrors.As(err, &unavailable), "got %v", err)
	})

	t.Run("too many clauses is a validation error", func(t *testing.T) {
		client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"root_cause":[{"type":"too_many_nested_clauses","reason":"too many"}],"type":"search_phase_execution_exception","reason":"all shards failed"},"status":400}`))
		})
		_, err := client.AggregationSearch(context.Background(), "resources", []byte(`{"size":0}`))
		var validation errors.Validation
		assert.True(t, stderrors.As(err, &validation), "got %v", err)
	})
}

func TestHTTPClientCount(t *testing.T) {
	t.Run("returns the count", func(t *testing.T) {
		client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"count":42,"_shards":{"total":1,"successful":1,"skipped":0,"failed":0}}`))
		})
		response, err := client.Count(context.Background(), "resources", []byte(`{"query":{"match_all":{}}}`))
		assert.NoError(t, err)
		assert.Equal(t, 42, response.Count)
	})

	t.Run("a failed shard is service unavailable, not a lower bound", func(t *testing.T) {
		client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"count":42,"_shards":{"total":2,"successful":1,"skipped":0,"failed":1}}`))
		})
		_, err := client.Count(context.Background(), "resources", []byte(`{"query":{"match_all":{}}}`))
		var unavailable errors.ServiceUnavailable
		assert.True(t, stderrors.As(err, &unavailable), "got %v", err)
	})
}

func TestHTTPClientGetMapping(t *testing.T) {
	t.Run("reads the single index's properties", func(t *testing.T) {
		client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"resources":{"mappings":{"properties":{"access_check_query":{"type":"keyword"},"tags":{"type":"keyword"}}}}}`))
		})
		mapping, err := client.GetMapping(context.Background(), "resources")
		assert.NoError(t, err)
		assert.Equal(t, "keyword", mapping["resources"].Properties["access_check_query"].Type)
	})

	t.Run("no index in the response is an error", func(t *testing.T) {
		client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{}`))
		})
		_, err := client.GetMapping(context.Background(), "resources")
		assert.Error(t, err)
	})

	t.Run("an alias preserves every backing index mapping", func(t *testing.T) {
		client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"resources-a":{"mappings":{"properties":{"access_check_query":{"type":"keyword"}}}},"resources-b":{"mappings":{"properties":{"access_check_query":{"type":"keyword"}}}}}`))
		})
		mapping, err := client.GetMapping(context.Background(), "resources")
		assert.NoError(t, err)
		assert.Len(t, mapping, 2)
		assert.Equal(t, "keyword", mapping["resources-a"].Properties["access_check_query"].Type)
		assert.Equal(t, "keyword", mapping["resources-b"].Properties["access_check_query"].Type)
	})

	t.Run("an HTTP error is an error", func(t *testing.T) {
		client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"type":"security_exception","reason":"no permissions"},"status":403}`))
		})
		_, err := client.GetMapping(context.Background(), "resources")
		assert.Error(t, err)
	})
}

func TestHTTPClientSearchCursor(t *testing.T) {
	t.Setenv("PAGE_TOKEN_SECRET", "12345678901234567890123456789012") // 32 chars
	fullPage := `{"took":1,"timed_out":false,"_shards":{"total":1,"successful":1,"failed":0},"hits":{"total":{"value":3},"hits":[` +
		`{"_id":"a-1","_source":{"object_type":"project_membership","object_id":"m-1","data":{"uid":"m-1"}},"sort":["a corp","a-1"]},` +
		`{"_id":"b-1","_source":{"object_type":"project_membership","object_id":"m-2","data":{"uid":"m-2"}},"sort":["b corp","b-1"]}]}}`

	tests := []struct {
		name         string
		body         string
		pageSize     int
		expectedSort []string
		expectCursor *string
	}{
		{
			name:         "a full sorted page keeps every hit's cursor and continues from the last",
			body:         fullPage,
			pageSize:     2,
			expectedSort: []string{`["a corp","a-1"]`, `["b corp","b-1"]`},
			expectCursor: func() *string { s := `["b corp","b-1"]`; return &s }(),
		},
		{
			name:         "a short page keeps every hit's cursor and carries no continuation",
			body:         fullPage,
			pageSize:     3,
			expectedSort: []string{`["a corp","a-1"]`, `["b corp","b-1"]`},
			expectCursor: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			})
			response, err := client.Search(context.Background(), "resources", []byte(`{"query":{"match_all":{}}}`), tc.pageSize)
			assert.NoError(t, err)
			assert.Len(t, response.Hits.Hits, len(tc.expectedSort))
			for i, hit := range response.Hits.Hits {
				assert.JSONEq(t, tc.expectedSort[i], string(hit.Sort), "hit %d keeps its own sort values", i)
			}
			if tc.expectCursor == nil {
				assert.Nil(t, response.SearchAfter)
				assert.Nil(t, response.PageToken)
				return
			}
			assert.NotNil(t, response.SearchAfter)
			assert.JSONEq(t, *tc.expectCursor, *response.SearchAfter)
			assert.NotNil(t, response.PageToken, "a full page also carries the opaque token for callers")
		})
	}
}

func TestHTTPClientSearchRefusesPartialResults(t *testing.T) {
	t.Run("asks OpenSearch to fail rather than answer partially", func(t *testing.T) {
		var gotQuery string
		client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			gotQuery = r.URL.RawQuery
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"took":1,"timed_out":false,"_shards":{"total":1,"successful":1,"failed":0},"hits":{"total":{"value":0},"hits":[]}}`))
		})
		response, err := client.Search(context.Background(), "resources", []byte(`{"query":{"match_all":{}}}`), 10)
		require.NoError(t, err)
		assert.Empty(t, response.Hits.Hits)
		assert.Contains(t, gotQuery, "allow_partial_search_results=false")
	})

	t.Run("a failed shard is service unavailable, not a shorter page", func(t *testing.T) {
		client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"took":1,"timed_out":false,"_shards":{"total":2,"successful":1,"failed":1,"failures":[{"shard":1,"reason":{"type":"circuit_breaking_exception"}}]},"hits":{"total":{"value":1},"hits":[{"_id":"a","_source":{"object_id":"a"},"sort":["alpha","a"]}]}}`))
		})
		response, err := client.Search(context.Background(), "resources", []byte(`{"query":{"match_all":{}}}`), 10)
		var unavailable errors.ServiceUnavailable
		assert.True(t, stderrors.As(err, &unavailable), "got %v", err)
		assert.Nil(t, response)
	})

	t.Run("a timed out search is service unavailable", func(t *testing.T) {
		client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"took":1,"timed_out":true,"_shards":{"total":1,"successful":1,"failed":0},"hits":{"total":{"value":0},"hits":[]}}`))
		})
		response, err := client.Search(context.Background(), "resources", []byte(`{"query":{"match_all":{}}}`), 10)
		var unavailable errors.ServiceUnavailable
		assert.True(t, stderrors.As(err, &unavailable), "got %v", err)
		assert.Nil(t, response)
	})

	t.Run("a search OpenSearch refused to answer whole is service unavailable", func(t *testing.T) {
		client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"root_cause":[],"type":"search_phase_execution_exception","reason":"Partial shards failure","phase":"query","grouped":true},"status":503}`))
		})
		response, err := client.Search(context.Background(), "resources", []byte(`{"query":{"match_all":{}}}`), 10)
		var unavailable errors.ServiceUnavailable
		assert.True(t, stderrors.As(err, &unavailable), "got %v", err)
		assert.Nil(t, response)
	})

	t.Run("a request OpenSearch rejected is the service's own fault, not an outage", func(t *testing.T) {
		client, _ := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"root_cause":[{"type":"parsing_exception","reason":"unknown key"}],"type":"parsing_exception","reason":"unknown key"},"status":400}`))
		})
		response, err := client.Search(context.Background(), "resources", []byte(`{"query":{"nope":{}}}`), 10)
		require.Error(t, err)
		var unavailable errors.ServiceUnavailable
		assert.False(t, stderrors.As(err, &unavailable), "got %v", err)
		assert.Nil(t, response)
	})

	t.Run("an unreachable OpenSearch is service unavailable", func(t *testing.T) {
		client, server := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {})
		server.Close()
		response, err := client.Search(context.Background(), "resources", []byte(`{"query":{"match_all":{}}}`), 10)
		var unavailable errors.ServiceUnavailable
		assert.True(t, stderrors.As(err, &unavailable), "got %v", err)
		assert.Nil(t, response)
	})
}

// TestHTTPClientSearchMintsCursorWithToken verifies that a full page yields both
// the opaque page token and the raw search_after cursor it encodes (the JSON
// sort values of the last hit), and that a short page yields neither.
func TestHTTPClientSearchMintsCursorWithToken(t *testing.T) {
	t.Setenv("PAGE_TOKEN_SECRET", "12345678901234567890123456789012")
	body := `{"hits":{"total":{"value":3},"hits":[` +
		`{"_id":"a","_score":1,"_source":{"object_id":"a"},"sort":["alpha","a"]},` +
		`{"_id":"b","_score":1,"_source":{"object_id":"b"},"sort":["beta","b"]}]}}`

	t.Run("full page", func(t *testing.T) {
		client, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		})
		resp, err := client.Search(context.Background(), "resources", []byte(`{"size":2}`), 2)
		require.NoError(t, err)
		require.NotNil(t, resp.PageToken)
		require.NotNil(t, resp.SearchAfter)
		assert.JSONEq(t, `["beta","b"]`, *resp.SearchAfter, "cursor is the last hit's sort values")
	})

	t.Run("short page", func(t *testing.T) {
		client, _ := newTestClient(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		})
		resp, err := client.Search(context.Background(), "resources", []byte(`{"size":5}`), 5)
		require.NoError(t, err)
		assert.Nil(t, resp.PageToken)
		assert.Nil(t, resp.SearchAfter)
	})
}
