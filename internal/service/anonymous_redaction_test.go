// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	stderrors "errors"
	"testing"

	"github.com/linuxfoundation/lfx-v2-query-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-query-service/internal/infrastructure/filter"
	"github.com/linuxfoundation/lfx-v2-query-service/internal/infrastructure/mock"
	"github.com/linuxfoundation/lfx-v2-query-service/pkg/constants"
	"github.com/linuxfoundation/lfx-v2-query-service/pkg/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// redactionTestProjectData returns a project data snapshot carrying every
// anonymously redacted field plus the fields that must stay visible.
func redactionTestProjectData() map[string]any {
	return map[string]any{
		"uid":                           "00000000-0000-0000-0000-000000000001",
		"slug":                          "example-foundation",
		"name":                          "Example Foundation",
		"public":                        true,
		"stage":                         "Active",
		"autojoin_enabled":              true,
		"contact_email":                 "contact@example.com",
		"contribution_agreement_needed": "Yes",
		"contribution_agreement_url":    "https://example.com/agreement.pdf",
		"created_at":                    "2026-01-01T00:00:00Z",
		"data_license":                  "CDLA-Permissive-2.0",
		"documentation_license":         "CC-BY-4.0",
		"entity_dissolution_date":       "2026-02-01",
		"entity_formation_document_url": "https://example.com/formation.pdf",
		"formation_date":                "2020-01-01",
		"funding":                       "Funded",
		"funding_model":                 []any{"Membership"},
		"governance_document_url":       "https://example.com/governance.pdf",
		"has_repositories":              false,
		"is_foundation":                 true,
		"legal_entity_name":             "Example Foundation Inc.",
		"legal_entity_type":             "Subsidiary",
		"legal_parent_uid":              "00000000-0000-0000-0000-000000000002",
		"software_license":              "Apache-2.0",
		"specification_license":         "Community Specification License 1.0",
		"updated_at":                    "2026-01-02T00:00:00Z",
	}
}

func TestRedactForAnonymous(t *testing.T) {
	project := model.Resource{Type: "project", ID: "p1", Data: redactionTestProjectData()}
	settings := model.Resource{Type: "project_settings", ID: "p1", Data: map[string]any{
		"uid":        "p1",
		"created_at": "2026-01-01T00:00:00Z",
	}}
	nonMap := model.Resource{Type: "project", ID: "p2", Data: "not a map"}

	input := []model.Resource{project, settings, nonMap}
	redacted := redactForAnonymous(input)

	require.Len(t, redacted, 3)
	assert.Equal(t, map[string]any{
		"uid":    "00000000-0000-0000-0000-000000000001",
		"slug":   "example-foundation",
		"name":   "Example Foundation",
		"public": true,
		"stage":  "Active",
	}, redacted[0].Data, "project keeps only the unrestricted fields")
	assert.Equal(t, settings.Data, redacted[1].Data, "types without redactions are unchanged")
	assert.Equal(t, "not a map", redacted[2].Data, "non-object data is passed through")

	assert.Equal(t, redactionTestProjectData(), input[0].Data, "input data is not mutated")
	assert.Empty(t, redactForAnonymous(nil))
}

func TestValidateAnonymousCriteria(t *testing.T) {
	project := "project"
	meeting := "meeting"
	createdAt := "data.created_at"
	name := "data.name"

	tests := []struct {
		name     string
		criteria model.SearchCriteria
		wantErr  bool
	}{
		{
			name:     "no filters",
			criteria: model.SearchCriteria{ResourceType: &project},
		},
		{
			name:     "unrestricted project filter",
			criteria: model.SearchCriteria{ResourceType: &project, Filters: []model.FieldFilter{{Field: "data.slug", Value: "x"}}},
		},
		{
			name:     "redacted field in filters",
			criteria: model.SearchCriteria{ResourceType: &project, Filters: []model.FieldFilter{{Field: "data.legal_entity_name", Value: "x"}}},
			wantErr:  true,
		},
		{
			name:     "license field in filters",
			criteria: model.SearchCriteria{ResourceType: &project, Filters: []model.FieldFilter{{Field: "data.software_license", Value: "Apache-2.0"}}},
			wantErr:  true,
		},
		{
			name:     "governance document field in filters_or",
			criteria: model.SearchCriteria{ResourceType: &project, FiltersOr: []model.FieldFilter{{Field: "data.slug", Value: "x"}, {Field: "data.governance_document_url", Value: "x"}}},
			wantErr:  true,
		},
		{
			name:     "agreement field addressed through a subfield",
			criteria: model.SearchCriteria{ResourceType: &project, FiltersAll: []model.FieldFilter{{Field: "data.contribution_agreement_needed.keyword", Value: "Yes"}}},
			wantErr:  true,
		},
		{
			name:     "redacted field in filters_all",
			criteria: model.SearchCriteria{ResourceType: &project, FiltersAll: []model.FieldFilter{{Field: "data.is_foundation", Value: "true"}}},
			wantErr:  true,
		},
		{
			name:     "redacted field in filters_or",
			criteria: model.SearchCriteria{ResourceType: &project, FiltersOr: []model.FieldFilter{{Field: "data.slug", Value: "x"}, {Field: "data.contact_email", Value: "x"}}},
			wantErr:  true,
		},
		{
			name:     "redacted field addressed through a subfield",
			criteria: model.SearchCriteria{ResourceType: &project, Filters: []model.FieldFilter{{Field: "data.legal_entity_type.keyword", Value: "x"}}},
			wantErr:  true,
		},
		{
			name:     "redacted date field",
			criteria: model.SearchCriteria{ResourceType: &project, DateField: &createdAt},
			wantErr:  true,
		},
		{
			name:     "unrestricted date field",
			criteria: model.SearchCriteria{ResourceType: &project, DateField: &name},
		},
		{
			name:     "redacted field without a type can match projects",
			criteria: model.SearchCriteria{Tags: []string{"x"}, Filters: []model.FieldFilter{{Field: "data.funding", Value: "x"}}},
			wantErr:  true,
		},
		{
			name:     "flat_object _valueAndPath subfield",
			criteria: model.SearchCriteria{ResourceType: &project, Filters: []model.FieldFilter{{Field: "data._valueAndPath", Value: "data.legal_entity_name=x"}}},
			wantErr:  true,
		},
		{
			name:     "flat_object _value subfield without a type",
			criteria: model.SearchCriteria{Tags: []string{"x"}, FiltersOr: []model.FieldFilter{{Field: "data._value", Value: "contact@example.com"}}},
			wantErr:  true,
		},
		{
			name:     "empty top-level segment",
			criteria: model.SearchCriteria{ResourceType: &project, FiltersAll: []model.FieldFilter{{Field: "data..legal_entity_name", Value: "x"}}},
			wantErr:  true,
		},
		{
			name:     "underscore date field",
			criteria: model.SearchCriteria{ResourceType: &project, DateField: stringPtr("data._value")},
			wantErr:  true,
		},
		{
			name:     "underscore field on another type is allowed",
			criteria: model.SearchCriteria{ResourceType: &meeting, Filters: []model.FieldFilter{{Field: "data._value", Value: "x"}}},
		},
		{
			name:     "same field name on another type is allowed",
			criteria: model.SearchCriteria{ResourceType: &meeting, Filters: []model.FieldFilter{{Field: "data.created_at", Value: "x"}}, DateField: &createdAt},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateAnonymousCriteria(tc.criteria)
			if !tc.wantErr {
				assert.NoError(t, err)
				return
			}
			var validation errors.Validation
			assert.True(t, stderrors.As(err, &validation), "expected a validation error, got %v", err)
		})
	}
}

func TestQueryResourcesAnonymousRedaction(t *testing.T) {
	project := "project"
	celOnRedacted := `data.legal_entity_name == "Example Foundation Inc."`

	tests := []struct {
		name          string
		principal     string
		criteria      model.SearchCriteria
		wantErr       bool
		wantResources int
		wantRedacted  bool
	}{
		{
			name:          "anonymous caller gets redacted project data",
			principal:     constants.AnonymousPrincipal,
			criteria:      model.SearchCriteria{ResourceType: &project},
			wantResources: 1,
			wantRedacted:  true,
		},
		{
			name:          "authenticated caller gets the whole project",
			principal:     "user123",
			criteria:      model.SearchCriteria{ResourceType: &project},
			wantResources: 1,
		},
		{
			name:          "anonymous cel_filter cannot match on a redacted field",
			principal:     constants.AnonymousPrincipal,
			criteria:      model.SearchCriteria{ResourceType: &project, CelFilter: &celOnRedacted},
			wantResources: 0,
		},
		{
			name:          "authenticated cel_filter still matches on the field",
			principal:     "user123",
			criteria:      model.SearchCriteria{ResourceType: &project, CelFilter: &celOnRedacted},
			wantResources: 1,
		},
		{
			name:      "anonymous filter on a redacted field is rejected",
			principal: constants.AnonymousPrincipal,
			criteria:  model.SearchCriteria{ResourceType: &project, Filters: []model.FieldFilter{{Field: "data.legal_entity_name", Value: "x"}}},
			wantErr:   true,
		},
		{
			name:          "authenticated filter on the field is allowed",
			principal:     "user123",
			criteria:      model.SearchCriteria{ResourceType: &project, Filters: []model.FieldFilter{{Field: "data.legal_entity_name", Value: "x"}}},
			wantResources: 1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			searcher := mock.NewMockResourceSearcher()
			searcher.ClearResources()
			searcher.AddResource(mock.NewResourceWithDefaults("project", "p1", redactionTestProjectData(), true))
			accessChecker := mock.NewMockAccessControlChecker()
			celFilter, err := filter.NewCELFilter()
			require.NoError(t, err)

			resourceSearch, err := NewResourceSearch(searcher, accessChecker, celFilter, DefaultConfig())
			require.NoError(t, err)

			ctx := context.WithValue(context.Background(), constants.PrincipalContextID, tc.principal)
			result, err := resourceSearch.QueryResources(ctx, tc.criteria)
			if tc.wantErr {
				var validation errors.Validation
				assert.True(t, stderrors.As(err, &validation), "expected a validation error, got %v", err)
				assert.Nil(t, result)
				return
			}
			require.NoError(t, err)
			require.Len(t, result.Resources, tc.wantResources)
			if tc.wantResources == 0 {
				return
			}

			data, ok := result.Resources[0].Data.(map[string]any)
			require.True(t, ok)
			assert.Equal(t, "00000000-0000-0000-0000-000000000001", data["uid"], "uid is never redacted")
			for field := range anonymousRedactedFields["project"] {
				_, present := data[field]
				assert.Equal(t, !tc.wantRedacted, present, "field %s", field)
			}
		})
	}
}

func TestQueryResourcesCountAnonymousRedaction(t *testing.T) {
	project := "project"
	criteria := model.SearchCriteria{ResourceType: &project, Filters: []model.FieldFilter{{Field: "data.is_foundation", Value: "true"}}}

	tests := []struct {
		name      string
		principal string
		wantErr   bool
	}{
		{name: "anonymous count on a redacted field is rejected", principal: constants.AnonymousPrincipal, wantErr: true},
		{name: "authenticated count on the field is allowed", principal: "user123"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			searcher := mock.NewMockResourceSearcher()
			searcher.ClearResources()
			accessChecker := mock.NewMockAccessControlChecker()
			accessChecker.DefaultResult = "allowed"
			resourceSearch := newTestResourceSearch(t, searcher, accessChecker)

			publicCriteria := criteria
			publicCriteria.PublicOnly = true
			privateCriteria := criteria
			privateCriteria.PrivateOnly = true

			ctx := context.WithValue(context.Background(), constants.PrincipalContextID, tc.principal)
			result, err := resourceSearch.QueryResourcesCount(ctx, publicCriteria, privateCriteria, model.CountAggregation{})
			if tc.wantErr {
				var validation errors.Validation
				assert.True(t, stderrors.As(err, &validation), "expected a validation error, got %v", err)
				assert.Nil(t, result)
				return
			}
			assert.NoError(t, err)
			assert.NotNil(t, result)
		})
	}
}
