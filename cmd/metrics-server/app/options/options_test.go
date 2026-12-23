// Copyright 2022 The Kubernetes Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package options

import (
	"testing"
	"time"

	"github.com/spf13/pflag"

	"k8s.io/component-base/logs"
)

func TestOptions_validate(t *testing.T) {
	for _, tc := range []struct {
		name               string
		options            *Options
		expectedErrorCount int
	}{
		{
			name: "can give --metric-resolution larger than --kubelet-request-timeout",
			options: &Options{
				MetricResolution: 10 * time.Second,
				KubeletClient:    &KubeletClientOptions{KubeletRequestTimeout: 9 * time.Second},
				Logging:          logs.NewOptions(),
			},
			expectedErrorCount: 0,
		},
		{
			name: "can not give --metric-resolution * 9/10 less than --kubelet-request-timeout",
			options: &Options{
				MetricResolution: 10 * time.Second,
				KubeletClient:    &KubeletClientOptions{KubeletRequestTimeout: 10 * time.Second},
				Logging:          logs.NewOptions(),
			},
			expectedErrorCount: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			errors := tc.options.validate()
			if len(errors) != tc.expectedErrorCount {
				t.Errorf("options.Validate() = %q, expected length %d", errors, tc.expectedErrorCount)
			}
		})
	}
}

func TestOptions_ApiserverConfig_profiling(t *testing.T) {
	for _, tc := range []struct {
		name                string
		args                []string
		profiling           bool
		contentionProfiling bool
		debugSocketPath     string
	}{
		{
			name:      "profiling is enabled by default",
			profiling: true,
		},
		{
			name: "profiling can be disabled",
			args: []string{"--profiling=false"},
		},
		{
			name:                "contention profiling and debug socket can be configured",
			args:                []string{"--contention-profiling", "--debug-socket-path=/tmp/debug.sock"},
			profiling:           true,
			contentionProfiling: true,
			debugSocketPath:     "/tmp/debug.sock",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := NewOptions()
			flags := pflag.NewFlagSet("test", pflag.ContinueOnError)
			for _, fs := range o.Flags().FlagSets {
				flags.AddFlagSet(fs)
			}
			if err := flags.Parse(tc.args); err != nil {
				t.Fatal(err)
			}
			// Don't create certificates and listeners
			o.SecureServing.BindPort = 0
			o.DisableAuthForTesting = true

			config, err := o.ApiserverConfig()
			if err != nil {
				t.Fatal(err)
			}
			if config.EnableProfiling != tc.profiling {
				t.Errorf("EnableProfiling = %v, want %v", config.EnableProfiling, tc.profiling)
			}
			if config.EnableContentionProfiling != tc.contentionProfiling {
				t.Errorf("EnableContentionProfiling = %v, want %v", config.EnableContentionProfiling, tc.contentionProfiling)
			}
			if config.DebugSocketPath != tc.debugSocketPath {
				t.Errorf("DebugSocketPath = %q, want %q", config.DebugSocketPath, tc.debugSocketPath)
			}
			if config.FlowControl != nil {
				t.Error("FlowControl is set, want priority and fairness to stay disabled")
			}
		})
	}
}
