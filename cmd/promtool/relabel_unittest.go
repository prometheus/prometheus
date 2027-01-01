// Copyright The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/prometheus/common/model"
	"go.yaml.in/yaml/v2"

	"github.com/prometheus/prometheus/model/labels"
	"github.com/prometheus/prometheus/model/relabel"
)

type relabelUnitTestFile struct {
	RelabelConfigs []*relabel.Config `yaml:"relabel_configs"`
	Tests          []relabelTestCase `yaml:"tests"`
}

type relabelTestCase struct {
	Name           string            `yaml:"name,omitempty"`
	InputLabels    map[string]string `yaml:"input_labels"`
	ExpectedLabels map[string]string `yaml:"expected_labels,omitempty"`
	Dropped        bool              `yaml:"dropped,omitempty"`
}

// RelabelUnitTest tests relabel configurations from the provided files.
func RelabelUnitTest(files ...string) int {
	failed := false
	for _, file := range files {
		fmt.Printf("Processing test file: %s\n", file)
		if errs := relabelUnitTest(file); len(errs) > 0 {
			fmt.Fprintln(os.Stderr, "  FAILED:")
			for _, err := range errs {
				fmt.Fprintln(os.Stderr, err)
			}
			failed = true
		} else {
			fmt.Println("  SUCCESS")
		}
		fmt.Println()
	}
	if failed {
		return failureExitCode
	}
	return successExitCode
}

func relabelUnitTest(filename string) []error {
	content, err := os.ReadFile(filename)
	if err != nil {
		return []error{err}
	}

	var testFile relabelUnitTestFile
	if err := yaml.UnmarshalStrict(content, &testFile); err != nil {
		return []error{err}
	}
	if len(testFile.RelabelConfigs) == 0 {
		return []error{errors.New("relabel_configs must contain at least one relabel configuration")}
	}
	if len(testFile.Tests) == 0 {
		return []error{errors.New("tests must contain at least one test case")}
	}
	for i, cfg := range testFile.RelabelConfigs {
		if cfg == nil {
			return []error{fmt.Errorf("relabel_configs[%d] must not be null", i)}
		}
		if err := cfg.Validate(model.UTF8Validation); err != nil {
			return []error{fmt.Errorf("relabel_configs[%d]: %w", i, err)}
		}
	}

	var errs []error
	for i, test := range testFile.Tests {
		name := test.Name
		if name == "" {
			name = fmt.Sprintf("unnamed#%d", i)
		}
		if test.Dropped && test.ExpectedLabels != nil {
			errs = append(errs, fmt.Errorf("test case %q: dropped and expected_labels are mutually exclusive", name))
			continue
		}
		if !test.Dropped && test.ExpectedLabels == nil {
			errs = append(errs, fmt.Errorf("test case %q: expected_labels is required when dropped is false", name))
			continue
		}

		builder := labels.NewBuilder(labels.FromMap(test.InputLabels))
		keep := relabel.ProcessBuilder(builder, testFile.RelabelConfigs...)
		if test.Dropped {
			if keep {
				errs = append(errs, fmt.Errorf("test case %q: expected label set to be dropped, got %s", name, builder.Labels().String()))
			}
			continue
		}
		if !keep {
			errs = append(errs, fmt.Errorf("test case %q: expected labels %s, got dropped", name, labels.FromMap(test.ExpectedLabels).String()))
			continue
		}

		expected := labels.FromMap(test.ExpectedLabels)
		actual := builder.Labels()
		if !labels.Equal(actual, expected) {
			errs = append(errs, fmt.Errorf("test case %q: expected labels %s, got %s", name, expected.String(), actual.String()))
		}
	}
	return errs
}
