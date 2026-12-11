package artexchart

import (
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"testing"

	"gopkg.in/yaml.v3"
)

// The enterprise store is initialized even with S3, so a read-only panel image
// needs a writable persistent restricted directory in both storage modes.
func TestEnterpriseRestrictedVolume(t *testing.T) {
	helm, err := exec.LookPath("helm")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("helm is required to validate the enterprise chart")
		}
		t.Skip("helm is not installed")
	}
	for _, claim := range []string{"", "existing-originals"} {
		t.Run("claim_"+claim, func(t *testing.T) {
			args := []string{"template", "enterprise", ".", "--kube-version", "1.31.0", "--set", "images.tag=test", "--set", "existingSecret=fixture", "--set-json", `sandbox.clusterCIDRs=["10.42.0.0/16"]`, "--set-json", `networkPolicy.apiServerCIDRs=["10.43.0.1/32"]`, "--set-string", "panel.env.ARTEX_ENTERPRISE=1", "--set-string", "panel.env.ARTEX_S3_ENDPOINT=https://objects.example.test", "--set-string", "persistence.restricted.existingClaim=" + claim}
			out, err := exec.Command(helm, args...).CombinedOutput()
			if err != nil {
				t.Fatalf("helm render: %v: %s", err, out)
			}
			var mounted, writable, pvc, initMounted bool
			var resolvedClaim string
			decoder := yaml.NewDecoder(bytes.NewReader(out))
			for {
				var doc struct {
					Kind     string `yaml:"kind"`
					Metadata struct {
						Name string `yaml:"name"`
					} `yaml:"metadata"`
					Spec struct {
						Template struct {
							Spec struct {
								Containers []struct {
									Name            string `yaml:"name"`
									SecurityContext struct {
										ReadOnlyRootFilesystem bool `yaml:"readOnlyRootFilesystem"`
									} `yaml:"securityContext"`
									VolumeMounts []struct {
										Name      string `yaml:"name"`
										MountPath string `yaml:"mountPath"`
										ReadOnly  bool   `yaml:"readOnly"`
									} `yaml:"volumeMounts"`
								} `yaml:"containers"`
								InitContainers []struct {
									VolumeMounts []struct {
										Name      string `yaml:"name"`
										MountPath string `yaml:"mountPath"`
									} `yaml:"volumeMounts"`
								} `yaml:"initContainers"`
								Volumes []struct {
									Name                  string `yaml:"name"`
									PersistentVolumeClaim struct {
										ClaimName string `yaml:"claimName"`
									} `yaml:"persistentVolumeClaim"`
								} `yaml:"volumes"`
							} `yaml:"spec"`
						} `yaml:"template"`
					} `yaml:"spec"`
				}
				if err := decoder.Decode(&doc); errors.Is(err, io.EOF) {
					break
				} else if err != nil {
					t.Fatal(err)
				}
				if doc.Kind == "PersistentVolumeClaim" && doc.Metadata.Name == "enterprise-artex-restricted" {
					pvc = true
				}
				if doc.Kind != "Deployment" || doc.Metadata.Name != "enterprise-artex-panel" {
					continue
				}
				for _, c := range doc.Spec.Template.Spec.Containers {
					if c.Name != "artex" {
						continue
					}
					if !c.SecurityContext.ReadOnlyRootFilesystem {
						t.Fatal("panel lost its read-only root")
					}
					for _, m := range c.VolumeMounts {
						if m.Name == "restricted" && m.MountPath == "/app/restricted" {
							mounted = true
							writable = !m.ReadOnly
						}
					}
				}
				for _, c := range doc.Spec.Template.Spec.InitContainers {
					for _, m := range c.VolumeMounts {
						if m.Name == "restricted" && m.MountPath == "/app/restricted" {
							initMounted = true
						}
					}
				}
				for _, v := range doc.Spec.Template.Spec.Volumes {
					if v.Name == "restricted" {
						resolvedClaim = v.PersistentVolumeClaim.ClaimName
					}
				}
			}
			want := "enterprise-artex-restricted"
			if claim != "" {
				want = claim
			}
			if !mounted || !writable || !initMounted || resolvedClaim != want || pvc != (claim == "") {
				t.Fatalf("restricted volume: mounted=%v writable=%v init=%v claim=%q pvc=%v", mounted, writable, initMounted, resolvedClaim, pvc)
			}
		})
	}
}
