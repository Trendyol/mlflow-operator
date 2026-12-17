package mlflow

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"

	mlflowv1alpha1 "github.com/Trendyol/mlflow-operator/api/v1alpha1"
)

const (
	tagPrefix            = "mlflowOperator-"
	cpuRequestTagName    = tagPrefix + "cpuRequest"
	cpuLimitTagName      = tagPrefix + "cpuLimit"
	memoryRequestTagName = tagPrefix + "memoryRequest"
	memoryLimitTagName   = tagPrefix + "memoryLimit"
	replicasTagName      = tagPrefix + "replicas"

	maxK8sNameLen = 63
	maxTagReplica = 100
)

// Model represents a single registered MLflow model version selected for Kubernetes serving.
type Model struct {
	Name    string
	Version string
	Stage   string
	Source  string
	RunID   string
	Tags    []ModelVersionTag
}

// OperatorTags holds validated Kubernetes deployment overrides parsed from MLflow model version tags.
type OperatorTags struct {
	CPURequest    *resource.Quantity
	CPULimit      *resource.Quantity
	MemoryRequest *resource.Quantity
	MemoryLimit   *resource.Quantity
	Replicas      *int32
}

// ParseOperatorTags parses mlflowOperator-* model version tags and returns valid overrides plus warnings for invalid values.
func ParseOperatorTags(tags []ModelVersionTag) (OperatorTags, []string) {
	var (
		parsed   OperatorTags
		warnings []string
	)

	for _, tag := range tags {
		switch tag.Key {
		case cpuRequestTagName:
			if q, ok := parsePositiveQuantity(tag.Key, tag.Value, &warnings); ok {
				parsed.CPURequest = &q
			}
		case cpuLimitTagName:
			if q, ok := parsePositiveQuantity(tag.Key, tag.Value, &warnings); ok {
				parsed.CPULimit = &q
			}
		case memoryRequestTagName:
			if q, ok := parsePositiveQuantity(tag.Key, tag.Value, &warnings); ok {
				parsed.MemoryRequest = &q
			}
		case memoryLimitTagName:
			if q, ok := parsePositiveQuantity(tag.Key, tag.Value, &warnings); ok {
				parsed.MemoryLimit = &q
			}
		case replicasTagName:
			val, err := strconv.ParseInt(strings.TrimSpace(tag.Value), 10, 32)
			if err != nil || val < 0 || val > maxTagReplica {
				warnings = append(warnings, fmt.Sprintf(
					"invalid %s tag %q: must be an integer between 0 and %d",
					tag.Key, tag.Value, maxTagReplica,
				))
				continue
			}
			r := int32(val)
			parsed.Replicas = &r
		}
	}

	return parsed, warnings
}

func parsePositiveQuantity(key, raw string, warnings *[]string) (resource.Quantity, bool) {
	q, err := resource.ParseQuantity(strings.TrimSpace(raw))
	if err != nil || q.Sign() <= 0 {
		*warnings = append(*warnings, fmt.Sprintf("invalid %s tag %q: must be a positive Kubernetes quantity", key, raw))
		return resource.Quantity{}, false
	}
	return q, true
}

// SanitizeModelDeploymentName produces a deterministic RFC 1035 / RFC 1123 DNS label (<=63 chars,
// always starting with a lowercase ASCII letter so it is valid for both Deployments and Services)
// with a collision-resistant hash derived from (modelName, version).
func SanitizeModelDeploymentName(crName, modelName, version string) string {
	digest := sha256.Sum256([]byte(modelName + "\x00" + version))
	hashSuffix := hex.EncodeToString(digest[:4]) // 8 hex chars

	cleanCR := sanitizeDNSLabelSegment(crName)
	cleanModel := sanitizeDNSLabelSegment(modelName)
	cleanVersion := sanitizeDNSLabelSegment(version)
	if cleanModel == "" {
		cleanModel = "model"
	}
	if cleanVersion == "" {
		cleanVersion = "v0"
	}

	// Reserve space for "-v" + version + "-" + hash8.
	tail := fmt.Sprintf("-v%s-%s", cleanVersion, hashSuffix)
	if len(tail) > 24 {
		tail = "-" + hashSuffix
	}

	prefix := cleanCR + "-mdl-" + cleanModel
	if cleanCR == "" {
		prefix = "mdl-" + cleanModel
	}
	if prefix[0] < 'a' || prefix[0] > 'z' {
		prefix = "m-" + prefix
	}

	maxPrefix := maxK8sNameLen - len(tail)
	if maxPrefix < 1 {
		return "mdl-" + hashSuffix
	}
	if len(prefix) > maxPrefix {
		prefix = strings.TrimRight(prefix[:maxPrefix], "-")
	}
	if prefix == "" || prefix[0] < 'a' || prefix[0] > 'z' {
		prefix = "mdl"
	}

	return prefix + tail
}

func sanitizeDNSLabelSegment(s string) string {
	lower := strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	b.Grow(len(lower))

	prevDash := false
	for i := range len(lower) {
		ch := lower[i]
		isAlphaNum := (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9')
		if isAlphaNum {
			b.WriteByte(ch)
			prevDash = false
		} else if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}

	return strings.Trim(b.String(), "-")
}

// FilterAndSelectModels filters model versions according to ModelServingSpec allowlists, stage filters,
// version policy, and maxModels cap in deterministic sorted order.
func FilterAndSelectModels(candidates []Model, spec *mlflowv1alpha1.ModelServingSpec) []Model {
	if spec == nil {
		return nil
	}

	allowedNames := makeStringSet(spec.ModelNames)
	allowedStages := makeLowerStringSet(spec.Stages)

	filtered := make([]Model, 0, len(candidates))
	for _, m := range candidates {
		if len(allowedNames) > 0 {
			if _, ok := allowedNames[m.Name]; !ok {
				continue
			}
		}
		if len(allowedStages) > 0 {
			if _, ok := allowedStages[strings.ToLower(m.Stage)]; !ok {
				continue
			}
		}
		filtered = append(filtered, m)
	}

	policy := spec.VersionPolicy
	if policy == "" {
		policy = mlflowv1alpha1.ModelVersionPolicyLatest
	}

	if policy == mlflowv1alpha1.ModelVersionPolicyLatest {
		latestByName := make(map[string]Model, len(filtered))
		for _, m := range filtered {
			existing, ok := latestByName[m.Name]
			if !ok || compareModelVersions(m.Version, existing.Version) > 0 {
				latestByName[m.Name] = m
			}
		}
		filtered = filtered[:0]
		for _, m := range latestByName {
			filtered = append(filtered, m)
		}
	}

	sort.Slice(filtered, func(i, j int) bool {
		if filtered[i].Name != filtered[j].Name {
			return filtered[i].Name < filtered[j].Name
		}
		return compareModelVersions(filtered[i].Version, filtered[j].Version) < 0
	})

	maxModels := int(spec.MaxModels)
	if maxModels <= 0 {
		maxModels = 20
	}
	if len(filtered) > maxModels {
		filtered = filtered[:maxModels]
	}

	return filtered
}

func compareModelVersions(a, b string) int {
	ai, aErr := strconv.ParseInt(a, 10, 64)
	bi, bErr := strconv.ParseInt(b, 10, 64)
	if aErr == nil && bErr == nil {
		switch {
		case ai < bi:
			return -1
		case ai > bi:
			return 1
		default:
			return 0
		}
	}
	return strings.Compare(a, b)
}

func makeStringSet(items []string) map[string]struct{} {
	if len(items) == 0 {
		return nil
	}
	s := make(map[string]struct{}, len(items))
	for _, item := range items {
		trimmed := strings.TrimSpace(item)
		if trimmed != "" {
			s[trimmed] = struct{}{}
		}
	}
	return s
}

func makeLowerStringSet(items []string) map[string]struct{} {
	if len(items) == 0 {
		return nil
	}
	s := make(map[string]struct{}, len(items))
	for _, item := range items {
		trimmed := strings.ToLower(strings.TrimSpace(item))
		if trimmed != "" {
			s[trimmed] = struct{}{}
		}
	}
	return s
}
