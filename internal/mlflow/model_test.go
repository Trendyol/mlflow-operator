package mlflow

import (
	"regexp"
	"strings"
	"testing"

	mlflowv1alpha1 "github.com/Trendyol/mlflow-operator/api/v1alpha1"
)

func TestParseOperatorTags(t *testing.T) {
	t.Parallel()

	tags := []ModelVersionTag{
		{Key: cpuRequestTagName, Value: "250m"},
		{Key: cpuLimitTagName, Value: "1"},
		{Key: memoryRequestTagName, Value: "256Mi"},
		{Key: memoryLimitTagName, Value: "1Gi"},
		{Key: replicasTagName, Value: "3"},
		{Key: "unrelated", Value: "ignored"},
	}

	parsed, warnings := ParseOperatorTags(tags)
	if len(warnings) != 0 {
		t.Fatalf("expected 0 warnings, got %v", warnings)
	}
	if parsed.CPURequest.String() != "250m" || parsed.CPULimit.String() != "1" {
		t.Fatalf("unexpected CPU quantities: %+v", parsed)
	}
	if parsed.MemoryRequest.String() != "256Mi" || parsed.MemoryLimit.String() != "1Gi" {
		t.Fatalf("unexpected Memory quantities: %+v", parsed)
	}
	if parsed.Replicas == nil || *parsed.Replicas != 3 {
		t.Fatalf("expected replicas=3, got %v", parsed.Replicas)
	}

	badTags := []ModelVersionTag{
		{Key: cpuRequestTagName, Value: "not-a-qty"},
		{Key: memoryLimitTagName, Value: "-10Mi"},
		{Key: replicasTagName, Value: "999"},
	}
	parsedBad, badWarnings := ParseOperatorTags(badTags)
	if len(badWarnings) != 3 {
		t.Fatalf("expected 3 warnings for bad tags, got %d: %v", len(badWarnings), badWarnings)
	}
	if parsedBad.CPURequest != nil || parsedBad.MemoryLimit != nil || parsedBad.Replicas != nil {
		t.Fatalf("expected no parsed bad overrides, got %+v", parsedBad)
	}
}

func TestSanitizeModelDeploymentName(t *testing.T) {
	t.Parallel()

	rfc1035 := regexp.MustCompile(`^[a-z]([-a-z0-9]*[a-z0-9])?$`)

	cases := []struct {
		cr    string
		model string
		ver   string
	}{
		{"mlflow", "Wine_Quality.Model", "1"},
		{"mlflow", "Wine-Quality-Model", "1"},
		{"01-mlflow", "fraud", "1"},
		{"very-long-mlflow-tracking-server-instance-name-in-prod", strings.Repeat("SuperLongModelName_", 4), "42"},
		{"mlflow", "___", "v1.0.0-beta+1"},
	}

	seen := make(map[string]struct{})
	for _, tc := range cases {
		got := SanitizeModelDeploymentName(tc.cr, tc.model, tc.ver)
		if len(got) == 0 || len(got) > 63 {
			t.Fatalf("invalid name length (%d): %q", len(got), got)
		}
		if !rfc1035.MatchString(got) {
			t.Fatalf("name %q does not match RFC 1035 DNS label (must start with [a-z])", got)
		}
		if _, dup := seen[got]; dup {
			t.Fatalf("unexpected collision for name %q", got)
		}
		seen[got] = struct{}{}
	}
}

func TestFilterAndSelectModels(t *testing.T) {
	t.Parallel()

	candidates := []Model{
		{Name: "fraud", Version: "2", Stage: "Production"},
		{Name: "fraud", Version: "10", Stage: "Production"},
		{Name: "fraud", Version: "11", Stage: "Staging"},
		{Name: "churn", Version: "1", Stage: "Production"},
		{Name: "ignored", Version: "1", Stage: "Production"},
	}

	selected := FilterAndSelectModels(candidates, &mlflowv1alpha1.ModelServingSpec{
		Enabled:       true,
		VersionPolicy: mlflowv1alpha1.ModelVersionPolicyLatest,
		Stages:        []string{"production"},
		ModelNames:    []string{"fraud", "churn"},
		MaxModels:     10,
	})

	if len(selected) != 2 {
		t.Fatalf("expected 2 models, got %+v", selected)
	}
	if selected[0].Name != "churn" || selected[0].Version != "1" {
		t.Fatalf("expected churn v1 first, got %+v", selected[0])
	}
	if selected[1].Name != "fraud" || selected[1].Version != "10" {
		t.Fatalf("expected numeric latest fraud v10 (not v2), got %+v", selected[1])
	}

	allSelected := FilterAndSelectModels(candidates, &mlflowv1alpha1.ModelServingSpec{
		Enabled:       true,
		VersionPolicy: mlflowv1alpha1.ModelVersionPolicyAll,
		MaxModels:     2,
	})
	if len(allSelected) != 2 {
		t.Fatalf("expected maxModels cap of 2, got %d", len(allSelected))
	}
}
