/*
Copyright The Volcano Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package helm

import (
	"os/exec"
	"testing"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// TestKeycloakProbes checks that the probes target Keycloak's management port
// with the scheme it uses, which switches to HTTPS when a certificate is
// configured. An empty scheme means HTTP.
func TestKeycloakProbes(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm is required for chart rendering tests")
	}
	clients := []string{"--set", "clients.app.secret=a,clients.router.secret=b,clients.admin.secret=c"}
	production := []string{
		"--set", "devMode=false,admin.existingSecret=admin,proxy.hostname=keycloak.example.com",
		"--set", "database.vendor=postgres,database.url=jdbc:postgresql://postgres:5432/keycloak",
		"--set", "database.username=keycloak,database.existingSecret=db",
		"--set", "cli.redirectUris={http://localhost:8000/callback},cli.webOrigins={http://localhost:8000}",
	}
	proxy := []string{"--set", "proxy.httpEnabled=true,proxy.headers=xforwarded"}
	tls := []string{"--set", "tls.existingSecret=keycloak-tls"}
	for _, tc := range []struct {
		name   string
		args   [][]string
		scheme corev1.URIScheme
	}{
		{"dev mode", [][]string{{"--set", "admin.password=admin"}}, ""},
		{"TLS at proxy", [][]string{production, proxy}, ""},
		{"TLS at Keycloak", [][]string{production, tls}, corev1.URISchemeHTTPS},
		{"TLS at proxy and Keycloak", [][]string{production, proxy, tls}, corev1.URISchemeHTTPS},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{"template", "keycloak", "../../manifests/charts/addons/keycloak", "--set", "admin.username=admin"}, clients...)
			for _, extra := range tc.args {
				args = append(args, extra...)
			}
			output, err := exec.Command("helm", args...).CombinedOutput()
			require.NoError(t, err, "%s", output)
			deployments, _ := decodeChart(t, output)
			deployment, ok := deployments["keycloak"]
			require.True(t, ok, "missing deployment keycloak")
			require.Len(t, deployment.Spec.Template.Spec.Containers, 1)
			container := deployment.Spec.Template.Spec.Containers[0]
			require.Contains(t, container.Ports, corev1.ContainerPort{Name: "management", ContainerPort: 9000, Protocol: corev1.ProtocolTCP})
			for name, probe := range map[string]*corev1.Probe{
				"startup": container.StartupProbe, "liveness": container.LivenessProbe, "readiness": container.ReadinessProbe,
			} {
				require.NotNil(t, probe, name)
				require.NotNil(t, probe.HTTPGet, name)
				require.Equal(t, intstr.FromString("management"), probe.HTTPGet.Port, name)
				require.Equal(t, tc.scheme, probe.HTTPGet.Scheme, name)
			}
		})
	}
}
