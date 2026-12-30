package k8s

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	sigsyaml "sigs.k8s.io/yaml"
)

// HelmRelease holds one decoded Helm v3 release revision.
type HelmRelease struct {
	Name         string
	Namespace    string
	Revision     int
	Status       string
	Chart        string
	ChartVersion string
	AppVersion   string
	Description  string
	Updated      time.Time
	Values       map[string]any
	Manifest     string
	History      []HelmRelease
}

type helmReleasePayload struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Version   int    `json:"version"`
	Info      struct {
		Status        string    `json:"status"`
		Description   string    `json:"description"`
		LastDeployed  time.Time `json:"last_deployed"`
	} `json:"info"`
	Chart struct {
		Metadata struct {
			Name       string `json:"name"`
			Version    string `json:"version"`
			AppVersion string `json:"appVersion"`
		} `json:"metadata"`
	} `json:"chart"`
	Config   map[string]any `json:"config"`
	Manifest string         `json:"manifest"`
}

// ListHelmReleases reads Helm v3 release Secrets (owner=helm) across namespace
// (or all namespaces when empty), returning the latest revision of each release
// with its full revision history attached.
func (c *Client) ListHelmReleases(ctx context.Context, namespace string) ([]HelmRelease, error) {
	secrets, err := c.clientset.CoreV1().Secrets(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: "owner=helm",
	})
	if err != nil {
		return nil, err
	}
	byKey := make(map[string][]HelmRelease)
	for i := range secrets.Items {
		sec := &secrets.Items[i]
		if sec.Type != "helm.sh/release.v1" {
			continue
		}
		raw, ok := sec.Data["release"]
		if !ok || len(raw) == 0 {
			continue
		}
		rel, err := decodeHelmRelease(raw)
		if err != nil {
			continue
		}
		if rel.Namespace == "" {
			rel.Namespace = sec.Namespace
		}
		key := rel.Namespace + "/" + rel.Name
		byKey[key] = append(byKey[key], rel)
	}

	out := make([]HelmRelease, 0, len(byKey))
	for _, revs := range byKey {
		sort.Slice(revs, func(i, j int) bool { return revs[i].Revision > revs[j].Revision })
		latest := revs[0]
		latest.History = revs
		out = append(out, latest)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Namespace != out[j].Namespace {
			return out[i].Namespace < out[j].Namespace
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// decodeHelmRelease decodes a Helm v3 Secret release blob (base64 + optional gzip + JSON).
func decodeHelmRelease(secretData []byte) (HelmRelease, error) {
	decoded, err := base64.StdEncoding.DecodeString(string(secretData))
	if err != nil {
		return HelmRelease{}, err
	}
	// Helm v3 gzips release JSON when the gzip magic header (0x1f 0x8b) is present.
	if len(decoded) >= 2 && decoded[0] == 0x1f && decoded[1] == 0x8b {
		gz, err := gzip.NewReader(bytes.NewReader(decoded))
		if err != nil {
			return HelmRelease{}, err
		}
		defer gz.Close()
		decoded, err = io.ReadAll(gz)
		if err != nil {
			return HelmRelease{}, err
		}
	}
	var p helmReleasePayload
	if err := json.Unmarshal(decoded, &p); err != nil {
		return HelmRelease{}, err
	}
	return HelmRelease{
		Name:         p.Name,
		Namespace:    p.Namespace,
		Revision:     p.Version,
		Status:       p.Info.Status,
		Chart:        p.Chart.Metadata.Name,
		ChartVersion: p.Chart.Metadata.Version,
		AppVersion:   p.Chart.Metadata.AppVersion,
		Description:  p.Info.Description,
		Updated:      p.Info.LastDeployed,
		Values:       p.Config,
		Manifest:     p.Manifest,
	}, nil
}

// FormatHelmRelease renders a readable detail report for a Helm release,
// including revision history, user-supplied values, and rendered manifest.
func FormatHelmRelease(r HelmRelease) string {
	var b strings.Builder
	writeKV(&b, "Release", r.Name)
	writeKV(&b, "Namespace", r.Namespace)
	writeKV(&b, "Revision", fmt.Sprintf("%d", r.Revision))
	writeKV(&b, "Status", r.Status)
	writeKV(&b, "Chart", r.Chart+"-"+r.ChartVersion)
	if r.AppVersion != "" {
		writeKV(&b, "App Version", r.AppVersion)
	}
	if !r.Updated.IsZero() {
		writeKV(&b, "Last Deployed", r.Updated.Format(time.RFC3339))
	}
	if r.Description != "" {
		writeKV(&b, "Description", r.Description)
	}

	if len(r.History) > 0 {
		b.WriteString("\nRevision History:\n")
		for _, h := range r.History {
			updated := ""
			if !h.Updated.IsZero() {
				updated = h.Updated.Format("2006-01-02 15:04")
			}
			fmt.Fprintf(&b, "  rev %-4d  %-12s  %-24s  %-16s  %s\n",
				h.Revision, h.Status, h.Chart+"-"+h.ChartVersion, updated, h.Description)
		}
	}

	b.WriteString("\nUser Values:\n")
	if len(r.Values) == 0 {
		b.WriteString("  <none>\n")
	} else if y, err := sigsyaml.Marshal(r.Values); err == nil {
		for _, ln := range strings.Split(strings.TrimRight(string(y), "\n"), "\n") {
			b.WriteString("  " + ln + "\n")
		}
	}

	if strings.TrimSpace(r.Manifest) != "" {
		b.WriteString("\nRendered Manifest:\n")
		b.WriteString(strings.TrimSpace(r.Manifest) + "\n")
	}
	return b.String()
}
