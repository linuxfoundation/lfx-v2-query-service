// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package opensearch

import "encoding/json"

// Config represents OpenSearch configuration
type Config struct {
	URL          string `json:"url"`
	Index        string `json:"index"`
	HistoryIndex string `json:"history_index"`
	Username     string `json:"-"`
	Password     string `json:"-"`
	// AWSSigV4 signs requests with the AWS credentials from the default
	// chain (IRSA in EKS), for Amazon OpenSearch Service domains with
	// fine-grained access control. Mutually exclusive with Username/Password.
	AWSSigV4 bool `json:"aws_sigv4"`
	// AWSRegion overrides the region from the default chain when signing.
	AWSRegion string `json:"aws_region"`
}

// SearchResponse represents the OpenSearch search response
type SearchResponse struct {
	Hits      `json:"hits"`
	PageToken *string `json:"last_item_id,omitempty"`
	// SearchAfter is the JSON-encoded sort values of the last hit, present
	// exactly when PageToken is; it is the cursor the token encodes.
	SearchAfter *string `json:"-"`
}

type CountResponse struct {
	Count int `json:"count"`
}

// AggregationBucket represents a single aggregation bucket.
type AggregationBucket struct {
	Key      string `json:"key"`
	DocCount uint64 `json:"doc_count"`
}

// TermsAggregation represents a terms aggregation response.
type TermsAggregation struct {
	DocCountErrorUpperBound uint64              `json:"doc_count_error_upper_bound"`
	SumOtherDocCount        uint64              `json:"sum_other_doc_count"`
	Buckets                 []AggregationBucket `json:"buckets"`
}

// CompositeBucket represents a single composite aggregation bucket. Key maps
// each composite source name to its value.
type CompositeBucket struct {
	Key      map[string]string `json:"key"`
	DocCount uint64            `json:"doc_count"`
}

// CompositeAggregation represents a composite aggregation response.
// AfterKey is absent on the last page.
type CompositeAggregation struct {
	AfterKey map[string]string `json:"after_key,omitempty"`
	Buckets  []CompositeBucket `json:"buckets"`
}

// CountAggregationResponse represents the aggregations a count request may
// ask for. Only the members present in the request are populated.
type CountAggregationResponse struct {
	// AccessKeys is the composite walk over the access-check field.
	AccessKeys *CompositeAggregation `json:"access_keys,omitempty"`
	// GroupBy is the prefix-restricted terms aggregation over tags.
	GroupBy *TermsAggregation `json:"group_by,omitempty"`
	// Tags is the composite walk over tags used for the cardinality metric.
	Tags *CompositeAggregation `json:"tags,omitempty"`
}

// FieldMapping is the subset of an OpenSearch field mapping the searcher
// inspects: the field type and its multi-field subfields.
type FieldMapping struct {
	Type   string                  `json:"type"`
	Fields map[string]FieldMapping `json:"fields,omitempty"`
}

// IndexMapping is the subset of a GET /<index>/_mapping response the
// searcher inspects: the top-level properties of the single index.
type IndexMapping struct {
	Properties map[string]FieldMapping `json:"properties"`
}

// IndexMappings retains every backing index returned for an index or alias.
type IndexMappings map[string]IndexMapping

// Hits represents the hits in the search response
type Hits struct {
	Total `json:"total"`
	Hits  []Hit `json:"hits"`
}

// Total represents the total number of hits
type Total struct {
	Value int `json:"value"`
}

// Hit represents a single search result hit
type Hit struct {
	ID     string          `json:"_id"`
	Score  float64         `json:"_score"`
	Source json.RawMessage `json:"_source"`
	// Sort holds the hit's sort values as a JSON array; empty when the
	// search carried no sort.
	Sort json.RawMessage `json:"sort,omitempty"`
}
