package otel

import "testing"

// TestBuildResource_CarriesServiceIdentity pins the resource identity the
// process resource is named by: the service name and version passed to
// buildResource must survive the merge with resource.Default(). The default
// resource always carries a service.name (unknown_service:... when
// OTEL_SERVICE_NAME is unset), so the merge order is what makes the explicit
// attributes win: they are the second argument to resource.Merge. This file
// is an internal test (package otel) because buildResource is unexported;
// init_test.go is package otel_test and cannot reach it.
func TestBuildResource_CarriesServiceIdentity(t *testing.T) {
	// Make what the default resource contributes deterministic: an ambient
	// OTEL_SERVICE_NAME or OTEL_SERVICE_VERSION would otherwise change the
	// conflict the explicit attributes have to win.
	t.Setenv("OTEL_SERVICE_NAME", "")
	t.Setenv("OTEL_SERVICE_VERSION", "")

	res, err := buildResource("blogflow", "1.2.3")
	if err != nil {
		t.Fatalf("buildResource: %v", err)
	}

	attr := func(key string) (string, bool) {
		for _, kv := range res.Attributes() {
			if string(kv.Key) == key {
				return kv.Value.AsString(), true
			}
		}
		return "", false
	}
	if name, ok := attr("service.name"); !ok || name != "blogflow" {
		t.Errorf("service.name = %q (present: %v), want blogflow", name, ok)
	}
	if version, ok := attr("service.version"); !ok || version != "1.2.3" {
		t.Errorf("service.version = %q (present: %v), want 1.2.3", version, ok)
	}
	if res.SchemaURL() == "" {
		t.Error("the merged resource has no schema URL")
	}
}
