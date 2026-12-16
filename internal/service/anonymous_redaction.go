// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"fmt"
	"strings"

	"github.com/linuxfoundation/lfx-v2-query-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-query-service/pkg/errors"
)

// anonymousRedactedFields lists, per resource type, the top-level data fields
// withheld from anonymous callers. Authenticated callers see the whole
// document. This is a stopgap until the owning service publishes these fields
// under a restricted attribute set; keep it in sync with the project service's
// own anonymous redaction.
var anonymousRedactedFields = map[string]map[string]struct{}{
	"project": fieldSet(
		"autojoin_enabled",
		"contact_email",
		"contribution_agreement_needed",
		"contribution_agreement_url",
		"created_at",
		"data_license",
		"documentation_license",
		"entity_dissolution_date",
		"entity_formation_document_url",
		"formation_date",
		"funding",
		"funding_model",
		"governance_document_url",
		"has_repositories",
		"is_foundation",
		"legal_entity_name",
		"legal_entity_type",
		"legal_parent_uid",
		"software_license",
		"specification_license",
		"updated_at",
	),
}

func fieldSet(fields ...string) map[string]struct{} {
	set := make(map[string]struct{}, len(fields))
	for _, field := range fields {
		set[field] = struct{}{}
	}
	return set
}

// redactForAnonymous returns a copy of resources with the anonymously
// redacted data fields of their type removed. The input slice and the data
// maps it holds are left untouched.
func redactForAnonymous(resources []model.Resource) []model.Resource {
	if len(resources) == 0 {
		return resources
	}
	redacted := make([]model.Resource, len(resources))
	for i, resource := range resources {
		redacted[i] = resource
		fields, ok := anonymousRedactedFields[resource.Type]
		if !ok {
			continue
		}
		data, ok := resource.Data.(map[string]any)
		if !ok {
			continue
		}
		kept := make(map[string]any, len(data))
		for key, value := range data {
			if _, drop := fields[key]; !drop {
				kept[key] = value
			}
		}
		redacted[i].Data = kept
	}
	return redacted
}

// validateAnonymousCriteria rejects anonymous queries that filter on a field
// redacted for a resource type the query can return; otherwise the match set
// would reveal the hidden values. A query without a type can return every
// type, so every redacted field is rejected for it. For such queries it also
// rejects an empty top-level segment and any segment starting with "_": data
// is a flat_object, whose internal _value and _valueAndPath subfields match
// every leaf value, including the redacted ones.
func validateAnonymousCriteria(criteria model.SearchCriteria) error {
	fields := make([]string, 0, len(criteria.Filters)+len(criteria.FiltersAll)+len(criteria.FiltersOr)+1)
	for _, filters := range [][]model.FieldFilter{criteria.Filters, criteria.FiltersAll, criteria.FiltersOr} {
		for _, filter := range filters {
			fields = append(fields, filter.Field)
		}
	}
	if criteria.DateField != nil {
		fields = append(fields, *criteria.DateField)
	}

	for _, field := range fields {
		name := dataFieldName(field)
		for resourceType, redacted := range anonymousRedactedFields {
			if criteria.ResourceType != nil && *criteria.ResourceType != resourceType {
				continue
			}
			if name == "" || strings.HasPrefix(name, "_") {
				return errors.NewValidation(fmt.Sprintf("filtering on %q requires authentication", strings.TrimPrefix(field, "data.")))
			}
			if _, hidden := redacted[name]; hidden {
				return errors.NewValidation(fmt.Sprintf("filtering on %q requires authentication", name))
			}
		}
	}
	return nil
}

// dataFieldName returns the top-level data field a filter field path targets:
// "data.legal_entity_name.keyword" targets "legal_entity_name".
func dataFieldName(field string) string {
	name := strings.TrimPrefix(field, "data.")
	if idx := strings.IndexByte(name, '.'); idx >= 0 {
		name = name[:idx]
	}
	return name
}
