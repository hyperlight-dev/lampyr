// SPDX-License-Identifier: Apache-2.0
// Copyright 2026 The Hyperlight Authors.

package fiberdintegration

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/hyperlight-dev/lampyr/k8s"
)

type persesDashboard struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Name    string   `json:"name"`
		Project string   `json:"project"`
		Tags    []string `json:"tags,omitempty"`
	} `json:"metadata"`
	Spec struct {
		Display struct {
			Name string `json:"name"`
		} `json:"display"`
		Variables       []json.RawMessage          `json:"variables"`
		Panels          map[string]json.RawMessage `json:"panels"`
		Layouts         []json.RawMessage          `json:"layouts"`
		Duration        string                     `json:"duration"`
		RefreshInterval string                     `json:"refreshInterval"`
		Links           []persesDashboardLink      `json:"links"`
	} `json:"spec"`
}

type persesDashboardLink struct {
	Name        string `json:"name"`
	URL         string `json:"url"`
	TargetBlank bool   `json:"targetBlank"`
}

func localPersesDashboard(jaegerURL string) (string, error) {
	var dashboard persesDashboard
	if err := json.Unmarshal([]byte(k8s.ObservabilityDashboard), &dashboard); err != nil {
		return "", fmt.Errorf("read shared Perses dashboard: %w", err)
	}
	panels := map[string]json.RawMessage{}
	var layouts []json.RawMessage
	for _, layout := range dashboard.Spec.Layouts {
		var grid struct {
			Spec struct {
				Display struct {
					Title string `json:"title"`
				} `json:"display"`
				Items []struct {
					Content struct {
						Ref string `json:"$ref"`
					} `json:"content"`
				} `json:"items"`
			} `json:"spec"`
		}
		if err := json.Unmarshal(layout, &grid); err != nil {
			return "", fmt.Errorf("read shared Perses layout: %w", err)
		}
		if grid.Spec.Display.Title != "Router" {
			continue
		}
		layouts = append(layouts, layout)
		for _, item := range grid.Spec.Items {
			key, ok := strings.CutPrefix(item.Content.Ref, "#/spec/panels/")
			panel, exists := dashboard.Spec.Panels[key]
			if !ok || !exists {
				return "", fmt.Errorf("shared Perses layout references missing panel %q", item.Content.Ref)
			}
			panels[key] = panel
		}
	}
	if len(layouts) == 0 || len(panels) == 0 {
		return "", fmt.Errorf("shared Perses dashboard has no Router panels")
	}
	dashboard.Metadata.Name = "lampyr-local"
	dashboard.Spec.Display.Name = "Lampyr Local"
	dashboard.Spec.Panels = panels
	dashboard.Spec.Layouts = layouts
	dashboard.Spec.Links = []persesDashboardLink{{
		Name: "Explore traces in Jaeger", URL: jaegerURL + "/search?service=lampyr-local&lookback=1h", TargetBlank: true,
	}}
	data, err := json.Marshal(dashboard)
	if err != nil {
		return "", fmt.Errorf("encode local Perses dashboard: %w", err)
	}
	return string(data), nil
}
