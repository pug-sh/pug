package config

import (
	"testing"

	"github.com/sethvargo/go-envconfig"
)

func TestDefaultOn(t *testing.T) {
	for _, tt := range []struct {
		name    string
		env     map[string]string
		want    DefaultOn
		wantErr bool
	}{
		{name: "unset", want: true},
		{name: "empty", env: map[string]string{"SETTING": ""}, want: true},
		{name: "true", env: map[string]string{"SETTING": "true"}, want: true},
		{name: "false", env: map[string]string{"SETTING": "false"}},
		{name: "0", env: map[string]string{"SETTING": "0"}},
		{name: "not a boolean", env: map[string]string{"SETTING": "off"}, wantErr: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var got struct {
				Setting DefaultOn `env:"SETTING,default=true"`
			}
			err := envconfig.ProcessWith(t.Context(), &envconfig.Config{Target: &got, Lookuper: envconfig.MapLookuper(tt.env)})
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, want an error: %v", err, tt.wantErr)
			}
			if got.Setting != tt.want {
				t.Errorf("got %v, want %v", got.Setting, tt.want)
			}
		})
	}
}
