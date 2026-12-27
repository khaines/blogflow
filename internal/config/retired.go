package config

import (
	"os"
	"reflect"
	"strings"

	"gopkg.in/yaml.v3"
)

// retired is a setting that BlogFlow does not read. site.yaml may still hold its
// key, with any value: only that it has a value is recorded.
type retired bool

func (r *retired) UnmarshalYAML(*yaml.Node) error {
	*r = true
	return nil
}

// retiredSettings names the retired settings that the configuration still holds.
func retiredSettings(cfg *Config) []string {
	found := retiredFields(reflect.ValueOf(*cfg), "")
	if os.Getenv("BLOGFLOW_CACHE_ENABLED") != "" {
		found = append(found, "BLOGFLOW_CACHE_ENABLED")
	}
	return found
}

func retiredFields(v reflect.Value, prefix string) (found []string) {
	for i := range v.NumField() {
		f := v.Type().Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
		switch {
		case f.Type == reflect.TypeFor[retired]():
			if v.Field(i).Bool() {
				found = append(found, prefix+name)
			}
		case f.Type.Kind() == reflect.Struct:
			found = append(found, retiredFields(v.Field(i), prefix+name+".")...)
		}
	}
	return found
}
