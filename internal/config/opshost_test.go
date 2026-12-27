package config

import "testing"

const (
	opsHostForm = "config validation failed (1 errors): server.ops_host: must be an IP address such as 127.0.0.1 or ::1, without brackets or a port; " +
		"a hostname is not accepted, and a zone such as %eth0 only with a link-local address (fe80::/10)"
	opsHostNoPort = "config validation failed (1 errors): server.ops_host: requires server.ops_port (or the deprecated server.metrics_port) to be set"
	opsHostEmpty  = "applying environment overrides: env var BLOGFLOW_SERVER_OPS_HOST is set but has no address. " +
		"Remove it to use server.ops_host from site.yaml, or give it a value. " +
		"If you remove it and BlogFlow finds no server.ops_host in site.yaml, the ops port is open on every address"
)

func TestOpsBindHost(t *testing.T) {
	for in, want := range map[string]string{
		"": "", "::": "", "0:0:0:0:0:0:0:0": "",
		"127.0.0.1": "127.0.0.1", "0.0.0.0": "0.0.0.0", "0:0:0:0:0:0:0:1": "::1", "fe80::1%eth0": "fe80::1%eth0",
		"::ffff:127.0.0.1": "127.0.0.1", "::ffff:0.0.0.0": "0.0.0.0",
		"localhost": "localhost", // not an address: Validate refuses it
	} {
		if got := (ServerConfig{OpsHost: in}).OpsBindHost(); got != want {
			t.Errorf("OpsBindHost(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestValidate_OpsHost(t *testing.T) {
	const port = "server:\n  ops_port: 9090\n  ops_host: "
	for _, c := range []struct{ name, yaml, want string }{
		{"IPv4", port + "127.0.0.1\n", ""},
		{"IPv6", port + "\"::1\"\n", ""},
		{"zone", port + "\"fe80::1%eth0\"\n", ""},
		{"empty in the file", port + "\"\"\n", ""},
		{"deprecated port alias", "server:\n  metrics_port: 9090\n  ops_host: 127.0.0.1\n", ""},
		{"hostname", port + "canary.example\n", opsHostForm},
		{"host and port", port + "127.0.0.1:9090\n", opsHostForm},
		{"brackets", port + "\"[::1]\"\n", opsHostForm},
		{"spaces around", port + "\" 127.0.0.1 \"\n", opsHostForm},
		{"range", port + "10.0.0.0/8\n", opsHostForm},
		{"zone on every address", port + "\"::%eth0\"\n", opsHostForm},
		{"zone on a mapped wildcard", port + "\"::ffff:0.0.0.0%eth0\"\n", opsHostForm},
		{"no ops port", "server:\n  ops_host: 127.0.0.1\n", opsHostNoPort},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := loadYAML(c.yaml)
			got := ""
			if err != nil {
				got = err.Error()
			}
			if got != c.want {
				t.Errorf("error = %q, want %q", got, c.want)
			}
		})
	}
}

func TestOpsHostEnv(t *testing.T) {
	const yaml = "server:\n  ops_port: 9090\n  ops_host: 127.0.0.1\n"
	const name = "BLOGFLOW_SERVER_OPS_HOST"

	t.Setenv(name, "::1")
	if cfg, err := loadYAML(yaml); err != nil || cfg.Server.OpsHost != "::1" {
		t.Errorf("the variable does not override site.yaml: %v", err)
	}
	t.Setenv(name, "canary.example")
	if _, err := loadYAML(yaml); err == nil || err.Error() != opsHostForm {
		t.Errorf("hostname in the variable: error = %v", err)
	}
	// Empty or blank is refused, with a value in the file and without one.
	for _, value := range []string{"", " \t "} {
		for _, file := range []string{yaml, "site:\n  title: T\n"} {
			t.Setenv(name, value)
			if _, err := loadYAML(file); err == nil || err.Error() != opsHostEmpty {
				t.Errorf("value %q, yaml %q: error = %v", value, file, err)
			}
		}
	}
}
