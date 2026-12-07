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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	yamlv2 "go.yaml.in/yaml/v2"
	yamlv3 "go.yaml.in/yaml/v3"

	"github.com/prometheus/prometheus/model/rulefmt"
	"github.com/prometheus/prometheus/promql/parser"
)

const checkOutputHelp = "Validation output format: text or json."

type checkReport struct {
	Version  int           `json:"version"`
	ExitCode int           `json:"exit_code"`
	Inputs   []*checkInput `json:"inputs"`
}

type checkInput struct {
	Path        string            `json:"path,omitempty"`
	Source      string            `json:"source"`
	Kind        string            `json:"kind"`
	ConfigPath  string            `json:"config_path,omitempty"`
	Diagnostics []checkDiagnostic `json:"diagnostics"`
}

type checkDiagnostic struct {
	Severity string `json:"severity"`
	Category string `json:"category"`
	Message  string `json:"message"`
	Line     int    `json:"line,omitempty"`
	Column   int    `json:"column,omitempty"`
}

type checkOutput struct {
	stdout, stderr io.Writer // Writers for the legacy validation text.
	report         *checkReport
}

func newCheckOutput(format string) *checkOutput {
	if format == "json" {
		return &checkOutput{stdout: io.Discard, stderr: io.Discard, report: &checkReport{Version: 1, Inputs: []*checkInput{}}}
	}
	return &checkOutput{stdout: os.Stdout, stderr: os.Stderr}
}

func (out *checkOutput) addInput(path, kind, configPath string) *checkInput {
	if out.report == nil {
		return nil
	}
	source := "file"
	if path == "" {
		source = "stdin"
	}
	input := &checkInput{Path: path, Source: source, Kind: kind, ConfigPath: configPath, Diagnostics: []checkDiagnostic{}}
	out.report.Inputs = append(out.report.Inputs, input)
	return input
}

func (input *checkInput) addDiagnostic(d checkDiagnostic) {
	if input != nil {
		input.Diagnostics = append(input.Diagnostics, d)
	}
}

// addYAMLDiagnostics keeps the line prefix of YAML type errors without copying
// the rest of the message, which can contain the offending value.
func (input *checkInput) addYAMLDiagnostics(err error) bool {
	if input == nil {
		return false
	}
	var issues []string
	if yamlErr, ok := errors.AsType[*yamlv2.TypeError](err); ok {
		issues = yamlErr.Errors
	} else if yamlErr, ok := errors.AsType[*yamlv3.TypeError](err); ok {
		issues = yamlErr.Errors
	}
	for _, issue := range issues {
		d := checkDiagnostic{Severity: "error", Category: "validation", Message: "Invalid YAML field or value."}
		if rest, ok := strings.CutPrefix(issue, "line "); ok {
			if number, _, ok := strings.Cut(rest, ":"); ok {
				if line, err := strconv.Atoi(number); err == nil && line > 0 {
					d.Line = line
				}
			}
		}
		input.addDiagnostic(d)
	}
	return len(issues) > 0
}

func (out *checkOutput) ruleErrors(input *checkInput, errs []error) (hasErrors bool) {
	if len(errs) == 0 {
		return false
	}
	fmt.Fprintln(out.stderr, "  FAILED:")
	for _, err := range errs {
		lint := errors.Is(err, errLint)
		hasErrors = hasErrors || !lint
		if input == nil {
			fmt.Fprintln(out.stderr, err.Error())
			continue
		}

		// Parser and lint errors may quote file contents. Only use fixed summaries.
		if !lint && input.addYAMLDiagnostics(err) {
			continue
		}
		d := checkDiagnostic{Severity: "error", Category: "validation", Message: "Could not parse or validate rules."}
		if lint {
			d = checkDiagnostic{Severity: "warning", Category: "lint", Message: "Duplicate rules found."}
		} else if _, ok := errors.AsType[*os.PathError](err); ok {
			d.Message = "Could not read the rule file."
		} else if node, ok := errors.AsType[*rulefmt.WrappedError](err); ok {
			d.Message = "Invalid rule or rule group."
			d.Line, d.Column = node.Position()
			if _, ok := errors.AsType[parser.ParseErrors](err); ok {
				d.Message = "Invalid PromQL expression in rule."
			}
		}
		input.addDiagnostic(d)
	}
	return hasErrors
}

func (out *checkOutput) finish(exitCode int) int {
	if out.report != nil {
		out.report.ExitCode = exitCode
		if err := json.NewEncoder(os.Stdout).Encode(out.report); err != nil {
			fmt.Fprintln(os.Stderr, "Could not write JSON validation report:", err)
			return failureExitCode
		}
	}
	return exitCode
}
