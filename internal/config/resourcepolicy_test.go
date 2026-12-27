package config

import "testing"

const resourcePolicyRefusal = "config validation failed (1 errors): server.cross_origin_resource_policy: " +
	"must be same-origin, same-site or cross-origin, in lower case. " +
	"BLOGFLOW_SERVER_CROSS_ORIGIN_RESOURCE_POLICY, if it is set, replaces the value from site.yaml"

// server.cross_origin_resource_policy takes three exact values, from site.yaml
// and from the variable; the refusal names them and not the refused value. #425
func TestValidate_CrossOriginResourcePolicy(t *testing.T) {
	const name = "BLOGFLOW_SERVER_CROSS_ORIGIN_RESOURCE_POLICY"
	check := func(yaml, want string) {
		t.Helper()
		cfg, err := loadYAML(yaml)
		switch {
		case want == "":
			if err == nil || err.Error() != resourcePolicyRefusal {
				t.Errorf("%q: err = %v, want the refusal", yaml, err)
			}
		case err != nil || cfg.Server.CrossOriginResourcePolicy != want:
			t.Errorf("%q: err = %v, config = %+v, want %q", yaml, err, cfg, want)
		}
	}

	unsetenv(t, name)
	check("site: {title: t}", "same-origin")
	check("server: {cross_origin_resource_policy: ~}", "same-origin")
	for _, v := range []string{"same-origin", "same-site", "cross-origin"} {
		check("server: {cross_origin_resource_policy: "+v+"}", v)
	}
	for _, v := range []string{`""`, `"  "`, "Cross-Origin", "Same-Origin", "none", `" cross-origin "`, `" same-origin "`} {
		check("server: {cross_origin_resource_policy: "+v+"}", "")
	}

	const file = "server: {cross_origin_resource_policy: cross-origin}"
	for _, v := range []string{"same-origin", "same-site", "cross-origin"} {
		t.Setenv(name, v)
		check(file, v)
	}
	for _, v := range []string{"", "  ", "Cross-Origin", "Same-Origin", "none", " cross-origin", " same-origin"} {
		t.Setenv(name, v)
		check(file, "")
	}
}
