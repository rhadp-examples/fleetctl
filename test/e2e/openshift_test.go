// Package e2e_test checks the OpenShift manifests of the fleet service and
// its broker in deploy/openshift: rendered offline with oc or kubectl wherever one of them
// is on PATH, and applied to a namespace of a cluster with cert-manager where
// FLEETD_E2E_NAMESPACE names one (`make e2e-openshift`).
package e2e_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/paho"

	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
	"github.com/rhadp/fleetctl/internal/pki"
	"github.com/rhadp/fleetctl/internal/testutil"
)

// The settings of the cluster checks, read from the environment. Only
// FLEETD_E2E_NAMESPACE turns them on; the others have defaults or are
// required once it is set. The names are also the placeholders of
// deploy/openshift/overlays/e2e/kustomization.yaml.
const (
	// namespaceEnv names an empty namespace of the cluster `oc` is logged
	// in to, with cert-manager installed.
	namespaceEnv = "FLEETD_E2E_NAMESPACE"
	// imageEnv names the fleet service's image, such as ghcr.io/rhadp/fleetd:<version>.
	imageEnv = "FLEETD_E2E_IMAGE"
	// bootstrapImageEnv names the image of the one-time Job; imageEnv's
	// unless set.
	bootstrapImageEnv = "FLEETD_E2E_BOOTSTRAP_IMAGE"
	// routeHostEnv is the route's host; fleetd-<namespace> under the
	// cluster's apps domain unless set.
	routeHostEnv = "FLEETD_E2E_ROUTE_HOST"
	// brokerRouteHostEnv is the host of the broker's route;
	// fleetd-broker-<namespace> under the cluster's apps domain unless set.
	brokerRouteHostEnv = "FLEETD_E2E_BROKER_ROUTE_HOST"
	// registryImageEnv names the registry front's image;
	// ghcr.io/rhadp/fleetreg:latest unless set.
	registryImageEnv = "FLEETD_E2E_REGISTRY_IMAGE"
	// registryRouteHostEnv is the host of the front's registry route;
	// fleetreg-<namespace> under the cluster's apps domain unless set.
	registryRouteHostEnv = "FLEETD_E2E_REGISTRY_ROUTE_HOST"
	// registryCredentialRouteHostEnv is the host of the front's credential
	// route; fleetreg-credential-<namespace> under the cluster's apps domain
	// unless set.
	registryCredentialRouteHostEnv = "FLEETD_E2E_REGISTRY_CREDENTIAL_ROUTE_HOST"
	// adminEmailEnv is the admin email of the first start.
	adminEmailEnv = "FLEETD_E2E_ADMIN_EMAIL"
	// fleetctlEnv names a fleetctl binary built with the Makefile's
	// FLEETCTL_LDFLAGS; the test builds one when it is not set.
	fleetctlEnv = "FLEETD_E2E_FLEETCTL"
	// noCertManagerKubeconfigEnv names the kubeconfig of a second cluster,
	// one without cert-manager.
	noCertManagerKubeconfigEnv = "FLEETD_E2E_NO_CERT_MANAGER_KUBECONFIG"
)

// defaultAdminEmail is the admin email when FLEETD_E2E_ADMIN_EMAIL is not set.
const defaultAdminEmail = "fleetd-e2e@example.com"

// defaultRegistryImage is the front's image when FLEETD_E2E_REGISTRY_IMAGE is
// not set.
const defaultRegistryImage = "ghcr.io/rhadp/fleetreg:latest"

const (
	// readyWithin bounds the wait for the fleet service after an apply or a
	// deleted pod.
	readyWithin = 120 * time.Second
	// firstStartLimit bounds the wait for the first start, which pulls the
	// image and waits for cert-manager; how long it took is recorded.
	firstStartLimit = 10 * time.Minute
	// ocTimeout bounds one run of oc.
	ocTimeout = 12 * time.Minute
	// renderTimeout bounds one offline run of oc or kubectl.
	renderTimeout = time.Minute
	// fleetctlTimeout bounds one run of fleetctl.
	fleetctlTimeout = time.Minute
	// httpTimeout bounds one request to the route.
	httpTimeout = 15 * time.Second
)

// Names of deploy/openshift/base the cluster checks look objects up by.
const (
	deploymentName = "fleetd"
	routeName      = "fleetd"
	// The broker's Deployment, Service, Route and server Certificate have
	// one name.
	brokerName = "fleetd-broker"
	// brokerClientCertificate is the Certificate of the fleet service as the
	// broker's client.
	brokerClientCertificate = "fleetd-broker-client"
	// brokerServerSecret and brokerClientSecret are where cert-manager keeps
	// the broker's server certificate and the fleet service's client
	// certificate.
	brokerServerSecret = "fleetd-broker-tls"
	brokerClientSecret = "fleetd-broker-client"
	brokerPodSelector  = "app.kubernetes.io/name=fleetd,app.kubernetes.io/component=broker"
	jobName            = "fleetd-bootstrap"
	serviceAccountName = "fleetd"
	adminTokenSecret   = "fleetd-admin-token"
	adminTokenKey      = "admin-token"
	caSecret           = "fleetd-ca"
	caCertificateName  = "fleetd-ca"
	// serverSecret is where cert-manager's openshift-routes controller keeps
	// the route's server certificate: the route's name and "-tls".
	serverSecret = "fleetd-tls"
	// routeCertificateName is the Certificate that controller keeps for the
	// route, which writes serverSecret: the route's name and "-cert".
	routeCertificateName = "fleetd-cert"
	// issuerNameAnnotation and issuerKindAnnotation, on a Route, ask that
	// controller for the route's certificate.
	issuerNameAnnotation = "cert-manager.io/issuer-name"
	issuerKindAnnotation = "cert-manager.io/issuer-kind"
	// certificateNameAnnotation is on the CertificateRequests cert-manager
	// makes for a Certificate, and names it.
	certificateNameAnnotation = "cert-manager.io/certificate-name"
	serverPodSelector         = "app.kubernetes.io/name=fleetd,app.kubernetes.io/component=server"
	// The registry front's Deployment, Service, container and registry
	// Route have one name; its credential Route and that Route's
	// Certificate another.
	registryName           = "fleetreg"
	registryCredentialName = "fleetreg-credential"
	// registryUpstreamSecret and registrySigningKeySecret are the two
	// Secrets of the front that the operator creates.
	registryUpstreamSecret   = "fleetreg-upstream"
	registrySigningKeySecret = "fleetreg-signing-key"
	// registryServerSecret and registryClientSecret are where cert-manager
	// keeps the certificate of the front's credential endpoint and the
	// front's client certificate for the broker.
	registryServerSecret = "fleetreg-credential-tls"
	registryClientSecret = "fleetreg-broker-client"
	fleetdPodSelector    = "app.kubernetes.io/name=fleetd"
)

// renderValues are the values the offline checks fill the e2e overlay with.
var renderValues = map[string]string{
	namespaceEnv:       "fleetd-render",
	imageEnv:           "ghcr.io/render/fleetd:render",
	bootstrapImageEnv:  "ghcr.io/render/fleetd:render",
	routeHostEnv:       "fleetd.apps.render.example.com",
	brokerRouteHostEnv: "fleetd-broker.apps.render.example.com",
	adminEmailEnv:      "render@example.com",

	registryImageEnv:               "ghcr.io/render/fleetreg:render",
	registryRouteHostEnv:           "fleetreg.apps.render.example.com",
	registryCredentialRouteHostEnv: "fleetreg-credential.apps.render.example.com",
}

// ---------------------------------------------------------------------------
// The manifests, rendered offline.
// ---------------------------------------------------------------------------

func TestEveryPodRunsUnderTheRestrictedSecurityContext(t *testing.T) {
	forEachOverlay(t, func(t *testing.T, objs []object) {
		templates := podTemplates(t, objs)
		if len(templates) != 4 {
			t.Fatalf("the manifests hold %d pod templates, want 4 (the fleet service's, the broker's, the registry front's and the Job's)", len(templates))
		}
		front := false
		for _, pod := range templates {
			for _, c := range pod.Spec.Containers {
				front = front || c.Name == registryName
			}
		}
		if !front {
			t.Error("no pod template is the registry front's")
		}
		for owner, pod := range templates {
			sc := pod.Spec.SecurityContext
			if sc.RunAsNonRoot == nil || !*sc.RunAsNonRoot {
				t.Errorf("%s: pod securityContext.runAsNonRoot is not true", owner)
			}
			if sc.SeccompProfile == nil || sc.SeccompProfile.Type != "RuntimeDefault" {
				t.Errorf("%s: pod seccompProfile is not RuntimeDefault", owner)
			}
			if sc.RunAsUser != nil || sc.RunAsGroup != nil || sc.FSGroup != nil || len(sc.SupplementalGroups) > 0 {
				t.Errorf("%s: the pod sets a user or group id; restricted-v2 assigns them", owner)
			}
			if pod.Spec.HostNetwork || pod.Spec.HostPID || pod.Spec.HostIPC {
				t.Errorf("%s: the pod uses the host's network, process or IPC namespace", owner)
			}
			writable := map[string]bool{}
			for _, v := range pod.Spec.Volumes {
				if v.HostPath != nil {
					t.Errorf("%s: volume %s is a host path", owner, v.Name)
				}
				if v.PersistentVolumeClaim != nil {
					writable[v.Name] = true
				}
			}
			for _, c := range slices.Concat(pod.Spec.InitContainers, pod.Spec.Containers) {
				where := owner + ": container " + c.Name
				csc := c.SecurityContext
				if csc == nil {
					t.Errorf("%s has no securityContext", where)
					continue
				}
				if csc.AllowPrivilegeEscalation == nil || *csc.AllowPrivilegeEscalation {
					t.Errorf("%s: allowPrivilegeEscalation is not false", where)
				}
				if csc.Privileged != nil && *csc.Privileged {
					t.Errorf("%s is privileged", where)
				}
				if csc.Capabilities == nil || !slices.Contains(csc.Capabilities.Drop, "ALL") || len(csc.Capabilities.Add) > 0 {
					t.Errorf("%s: capabilities are not drop [ALL] with none added", where)
				}
				if csc.RunAsUser != nil || csc.RunAsGroup != nil {
					t.Errorf("%s sets a user or group id", where)
				}
				if csc.ReadOnlyRootFilesystem == nil || !*csc.ReadOnlyRootFilesystem {
					t.Errorf("%s: readOnlyRootFilesystem is not true", where)
				}
				for _, p := range c.Ports {
					if p.HostPort != 0 {
						t.Errorf("%s publishes host port %d", where, p.HostPort)
					}
				}
				for _, kind := range []string{"cpu", "memory"} {
					if c.Resources.Requests[kind] == "" || c.Resources.Limits[kind] == "" {
						t.Errorf("%s: no %s request and limit", where, kind)
					}
				}
				for _, m := range c.VolumeMounts {
					if !m.ReadOnly && !writable[m.Name] {
						t.Errorf("%s mounts %s writable at %s; the volume is the only writable path", where, m.Name, m.MountPath)
					}
				}
			}
		}
	})
}

func TestTheFleetServiceIsPublishedOnlyThroughItsServiceAndAnEdgeRoute(t *testing.T) {
	forEachOverlay(t, func(t *testing.T, objs []object) {
		assertPublishedOnlyThroughAnEdgeRoute(t, objs)

		// The route asks for its certificate, and the manifests hold none:
		// the first apply depends on no Secret cert-manager has yet to make.
		routeObj := named(t, objs, "Route", routeName)
		route := spec[routeSpec](t, routeObj)
		if route.Host == "" {
			t.Error("the route names no host for its certificate")
		}
		if route.TLS.Certificate != "" || route.TLS.Key != "" {
			t.Error("the manifests hold a certificate or key for the route")
		}
		if kind := routeObj.Metadata.Annotations[issuerKindAnnotation]; kind != "" && kind != "Issuer" {
			t.Errorf("the route's certificate is asked of a %s, want an Issuer of the namespace", kind)
		}
		name := routeObj.Metadata.Annotations[issuerNameAnnotation]
		if issuer := find(objs, "Issuer", name); issuer == nil || spec[issuerSpec](t, *issuer).CA == nil {
			t.Errorf("the route's certificate is not asked of the CA issuer: %s is %q", issuerNameAnnotation, name)
		}
		for _, o := range ofKind(objs, "Certificate") {
			if c := spec[certificateSpec](t, o); slices.Contains(c.DNSNames, route.Host) || c.SecretName == serverSecret {
				t.Errorf("the manifests hold the Certificate %s for the route's host: the route's is the controller's to make", o.Metadata.Name)
			}
		}
	})
}

func TestTheBrokerIsPublishedThroughAPassthroughRouteUnderACertificateForItsHost(t *testing.T) {
	forEachOverlay(t, func(t *testing.T, objs []object) {
		d := named(t, objs, "Deployment", brokerName)
		pod := spec[deploymentSpec](t, d).Template
		c := fleetdContainer(t, pod.Spec)
		if !slices.Equal(c.Args, []string{"broker"}) || len(c.Command) > 0 {
			t.Errorf("the broker runs command %v args %v, want the image's fleetd with broker", c.Command, c.Args)
		}
		fleetd := fleetdContainer(t, spec[deploymentSpec](t, named(t, objs, "Deployment", deploymentName)).Template.Spec)
		if c.Image != fleetd.Image {
			t.Errorf("the broker runs the image %q, the fleet service %q: want the same", c.Image, fleetd.Image)
		}
		if !hasPort(c, 8883) {
			t.Errorf("the broker's container declares no port 8883: %+v", c.Ports)
		}
		if sa := pod.Spec.ServiceAccountName; sa != "" && sa != "default" {
			t.Errorf("the broker runs as the service account %q: it asks nothing of the cluster's API", sa)
		}
		if got := rulesOf(t, objs, "default", ""); len(got) != 0 {
			t.Errorf("the default service account, the broker's, may %v, want nothing", got)
		}
		assertMountsNoCAKey(t, pod.Spec, caSecretName(t, objs))

		service := named(t, objs, "Service", brokerName)
		if sel := spec[serviceSpec](t, service).Selector; len(sel) == 0 || !subset(sel, pod.Metadata.Labels) {
			t.Errorf("the Service %s selects %v, which the broker's pod (%v) does not carry", brokerName, sel, pod.Metadata.Labels)
		}
		route := spec[routeSpec](t, named(t, objs, "Route", brokerName))
		if route.To.Kind != "Service" || route.To.Name != brokerName {
			t.Errorf("the broker's Route leads to %s %s, want Service %s", route.To.Kind, route.To.Name, brokerName)
		}
		if route.TLS == nil || route.TLS.Termination != "passthrough" {
			t.Fatalf("the broker's Route's TLS is %+v, want passthrough: the broker reads the device's certificate", route.TLS)
		}
		if route.TLS.Certificate != "" || route.TLS.Key != "" || route.TLS.ExternalCertificate != nil {
			t.Error("the broker's Route holds a certificate: the router ends no TLS on it")
		}

		// The broker's certificate is for the names its two kinds of client
		// call it by, and the fleet service's is a client's; both are under
		// the issuer that signs the device certificates.
		issuer := env(fleetd, "FLEETD_SIGNER_ISSUER")
		server := spec[certificateSpec](t, named(t, objs, "Certificate", brokerName))
		client := spec[certificateSpec](t, named(t, objs, "Certificate", brokerClientCertificate))
		for name, cert := range map[string]certificateSpec{brokerName: server, brokerClientCertificate: client} {
			if cert.IsCA || cert.IssuerRef.Kind != "Issuer" || cert.IssuerRef.Name != issuer {
				t.Errorf("the Certificate %s: isCA %v, issuerRef %+v; want a leaf under the Issuer %s", name, cert.IsCA, cert.IssuerRef, issuer)
			}
		}
		if server.SecretName != brokerServerSecret || client.SecretName != brokerClientSecret {
			t.Errorf("the Certificates write the Secrets %q and %q, want %s and %s", server.SecretName, client.SecretName, brokerServerSecret, brokerClientSecret)
		}
		if want := []string{brokerName, route.Host}; !slices.Equal(server.DNSNames, want) {
			t.Errorf("the broker's certificate names %v, want %v: the Service and the route's host", server.DNSNames, want)
		}
		if client.CommonName != "fleet-service" {
			t.Errorf("the client certificate has the common name %q, want fleet-service", client.CommonName)
		}

		// The fleet service is told both addresses.
		if got, want := env(fleetd, "FLEETD_BROKER_URL"), "tls://"+brokerName+":8883"; got != want {
			t.Errorf("FLEETD_BROKER_URL = %q, want %q", got, want)
		}
		if got, want := expandedEnv(fleetd, "FLEETD_BROKER_PUBLIC_URL"), "tls://"+route.Host+":443"; got != want {
			t.Errorf("FLEETD_BROKER_PUBLIC_URL = %q, want %q", got, want)
		}
		job := fleetdContainer(t, spec[jobSpec](t, one(t, objs, "Job")).Template.Spec)
		for _, e := range job.Env {
			if strings.HasPrefix(e.Name, "FLEETD_BROKER_") {
				t.Errorf("the Job is given %s: its pod template cannot change once it exists", e.Name)
			}
		}
	})
}

func TestTheFleetServiceMayOnlyAskForDeviceCertificatesAndForItsCertificatesAndItsRouteAnew(t *testing.T) {
	forEachOverlay(t, func(t *testing.T, objs []object) {
		if bindings := ofKind(objs, "ClusterRoleBinding"); len(bindings) > 0 {
			t.Errorf("the manifests bind cluster-wide roles: %v", names(bindings))
		}
		deployment := spec[deploymentSpec](t, named(t, objs, "Deployment", deploymentName))
		job := spec[jobSpec](t, one(t, objs, "Job"))

		fleetdSA := deployment.Template.Spec.ServiceAccountName
		if fleetdSA == "" || fleetdSA == "default" {
			t.Fatalf("the fleet service runs as service account %q, want one of its own", fleetdSA)
		}
		// Device certificates are CertificateRequests. Its own Certificates,
		// the broker's, its own as the broker's client and its route's, it may
		// read and have issued anew, which is an update of their status, by
		// name: not the CA's own Certificate, and no other. Its route it may
		// read and update, for the route's certificate to be filled anew.
		certManager, own := []string{"cert-manager.io"}, []string{brokerName, brokerClientCertificate, routeCertificateName}
		want := []policyRule{
			{APIGroups: certManager, Resources: []string{"certificaterequests"}, Verbs: []string{"create", "delete", "get"}},
			{APIGroups: certManager, Resources: []string{"certificates"}, ResourceNames: own, Verbs: []string{"get"}},
			{APIGroups: certManager, Resources: []string{"certificates/status"}, ResourceNames: own, Verbs: []string{"update"}},
			{APIGroups: []string{"route.openshift.io"}, Resources: []string{"routes"}, ResourceNames: []string{routeName}, Verbs: []string{"get", "update"}},
		}
		if got := rulesOf(t, objs, fleetdSA, ""); !sameRules(got, want) {
			t.Errorf("the fleet service's service account may %v, want %v", got, want)
		}
		// The route's Certificate is not in the manifests: cert-manager's
		// openshift-routes controller makes it for the route its annotations
		// name an issuer for.
		for _, name := range own[:2] {
			if find(objs, "Certificate", name) == nil {
				t.Errorf("the fleet service may have the Certificate %s issued anew, which the manifests do not hold", name)
			}
		}
		if find(objs, "Certificate", routeCertificateName) != nil {
			t.Errorf("the manifests hold a Certificate %s, which is the openshift-routes controller's to make", routeCertificateName)
		}
		if r := named(t, objs, "Route", routeName); r.Metadata.Annotations["cert-manager.io/issuer-name"] != caCertificateName {
			t.Errorf("the route %s asks the openshift-routes controller for no certificate of the issuer %s: its annotations are %v", routeName, caCertificateName, r.Metadata.Annotations)
		}

		jobSA := job.Template.Spec.ServiceAccountName
		if jobSA == "" || jobSA == "default" || jobSA == fleetdSA {
			t.Fatalf("the Job runs as service account %q, want one of its own", jobSA)
		}
		for _, r := range rulesOf(t, objs, jobSA, "") {
			if !slices.Equal(r.APIGroups, []string{""}) || !slices.Equal(r.Resources, []string{"secrets"}) {
				t.Errorf("the Job's service account may %v on %v %v, want only secrets", r.Verbs, r.APIGroups, r.Resources)
			}
			for _, v := range r.Verbs {
				if v != "create" && v != "get" {
					t.Errorf("the Job's service account may %s secrets, want only create and get", v)
				}
			}
		}
		if verbs := verbsOn(rulesOf(t, objs, jobSA, ""), "secrets"); !slices.Equal(verbs, []string{"create", "get"}) {
			t.Errorf("the Job's service account may %v secrets, want create and get", verbs)
		}

		if got := rulesOf(t, objs, "router", "openshift-ingress"); len(got) != 0 {
			t.Errorf("the router's service account may %v, want nothing: the route carries its certificate", got)
		}

		assertMountsNoCAKey(t, deployment.Template.Spec, caSecretName(t, objs))
	})
}

func TestTheFleetServiceStartsOnlyWithTheAdminTokenAndTheCACertificate(t *testing.T) {
	forEachOverlay(t, func(t *testing.T, objs []object) {
		pod := spec[deploymentSpec](t, named(t, objs, "Deployment", deploymentName)).Template.Spec
		c := fleetdContainer(t, pod)
		ca := caSecretName(t, objs)

		var adminToken, caMount *volumeMount
		for _, v := range pod.Volumes {
			if v.Secret == nil {
				continue
			}
			if v.Secret.Optional != nil && *v.Secret.Optional {
				t.Errorf("the Secret %s is mounted as optional: the pod would start without it", v.Secret.SecretName)
			}
			for i, m := range c.VolumeMounts {
				if m.Name != v.Name {
					continue
				}
				switch v.Secret.SecretName {
				case adminTokenSecret:
					adminToken = &c.VolumeMounts[i]
				case ca:
					caMount = &c.VolumeMounts[i]
				}
			}
		}
		if adminToken == nil {
			t.Errorf("the fleet service does not mount the Secret %s, so it could start before the Job", adminTokenSecret)
		}
		if caMount == nil {
			t.Fatalf("the fleet service does not mount the CA's Secret %s", ca)
		}
		caFile := env(c, "FLEETD_CA_CERT_FILE")
		if caFile != filepath.Join(caMount.MountPath, "ca.crt") {
			t.Errorf("FLEETD_CA_CERT_FILE = %q, want ca.crt of the CA's Secret mounted at %s", caFile, caMount.MountPath)
		}
		if got := env(c, "FLEETD_SIGNER"); got != "cert-manager" {
			t.Errorf("FLEETD_SIGNER = %q, want cert-manager", got)
		}
		if env(c, "FLEETD_CA_KEY_FILE") != "" {
			t.Error("FLEETD_CA_KEY_FILE is set: the fleet service holds no CA key")
		}
		issuer := find(objs, "Issuer", env(c, "FLEETD_SIGNER_ISSUER"))
		if issuer == nil {
			t.Fatalf("FLEETD_SIGNER_ISSUER = %q names no Issuer of the manifests", env(c, "FLEETD_SIGNER_ISSUER"))
		}
		if s := spec[issuerSpec](t, *issuer); s.CA == nil || s.CA.SecretName != ca {
			t.Errorf("FLEETD_SIGNER_ISSUER names %s, which is not the CA issuer over %s", issuer.Metadata.Name, ca)
		}
	})
}

func TestTheFleetServiceRunsAsOnePodOnItsVolumeReadyOnReadyz(t *testing.T) {
	forEachOverlay(t, func(t *testing.T, objs []object) {
		d := spec[deploymentSpec](t, named(t, objs, "Deployment", deploymentName))
		if d.Replicas == nil || *d.Replicas != 1 {
			t.Errorf("replicas = %v, want 1", d.Replicas)
		}
		if d.Strategy.Type != "Recreate" {
			t.Errorf("strategy = %q, want Recreate: the old pod must release the volume first", d.Strategy.Type)
		}
		pod := d.Template.Spec
		c := fleetdContainer(t, pod)
		if !slices.Equal(c.Args, []string{"serve"}) || len(c.Command) > 0 {
			t.Errorf("the container runs command %v args %v, want the image's fleetd with serve", c.Command, c.Args)
		}
		if got := env(c, "FLEETD_ADDR"); got != "0.0.0.0:8080" {
			t.Errorf("FLEETD_ADDR = %q, want 0.0.0.0:8080", got)
		}
		if !hasPort(c, 8080) {
			t.Errorf("the container declares no port 8080: %+v", c.Ports)
		}
		if pod.EnableServiceLinks == nil || *pod.EnableServiceLinks {
			t.Error("enableServiceLinks is not false: the Service fleetd would put FLEETD_* variables into the pod")
		}
		for name, p := range map[string]*probe{"readiness": c.ReadinessProbe, "liveness": c.LivenessProbe} {
			wantPath := map[string]string{"readiness": "/readyz", "liveness": "/healthz"}[name]
			if p == nil || p.HTTPGet == nil || p.HTTPGet.Path != wantPath || !probesPort(c, p.HTTPGet.Port, 8080) {
				t.Errorf("%s probe = %+v, want GET %s on port 8080", name, p, wantPath)
			}
		}

		data := dataMount(t, objs, pod, c)
		for _, name := range []string{"FLEETD_DB", "XDG_CONFIG_HOME", "TMPDIR"} {
			if v := env(c, name); v == "" || !within(v, data) {
				t.Errorf("%s = %q, want a path on the volume at %s", name, v, data)
			}
		}
		pvc := spec[pvcSpec](t, one(t, objs, "PersistentVolumeClaim"))
		if !slices.Equal(pvc.AccessModes, []string{"ReadWriteOnce"}) {
			t.Errorf("the volume's access modes are %v, want ReadWriteOnce", pvc.AccessModes)
		}
	})
}

func TestTheBootstrapJobRunsOnceOnTheFleetServicesNodeAndVolume(t *testing.T) {
	forEachOverlay(t, func(t *testing.T, objs []object) {
		d := spec[deploymentSpec](t, named(t, objs, "Deployment", deploymentName))
		job := spec[jobSpec](t, one(t, objs, "Job"))
		pod := job.Template.Spec
		c := fleetdContainer(t, pod)

		if !slices.Equal(c.Args, []string{"bootstrap"}) || len(c.Command) > 0 {
			t.Errorf("the Job runs command %v args %v, want the image's fleetd with bootstrap", c.Command, c.Args)
		}
		if job.TTLSecondsAfterFinished != nil {
			t.Error("the Job has ttlSecondsAfterFinished: a removed Job would run again at the next apply")
		}
		if job.BackoffLimit == nil || *job.BackoffLimit > 3 {
			t.Errorf("backoffLimit = %v, want a small one", job.BackoffLimit)
		}
		if pod.RestartPolicy != "Never" && pod.RestartPolicy != "OnFailure" {
			t.Errorf("restartPolicy = %q", pod.RestartPolicy)
		}

		if pod.Affinity == nil || pod.Affinity.PodAffinity == nil || len(pod.Affinity.PodAffinity.Required) != 1 {
			t.Fatal("the Job's pod has no required pod affinity")
		}
		term := pod.Affinity.PodAffinity.Required[0]
		if term.TopologyKey != "kubernetes.io/hostname" {
			t.Errorf("pod affinity topologyKey = %q, want kubernetes.io/hostname", term.TopologyKey)
		}
		if len(term.LabelSelector.MatchLabels) == 0 || !subset(term.LabelSelector.MatchLabels, d.Template.Metadata.Labels) {
			t.Errorf("pod affinity selects %v, which the fleet service's pod (%v) does not carry", term.LabelSelector.MatchLabels, d.Template.Metadata.Labels)
		}
		if subset(d.Selector.MatchLabels, job.Template.Metadata.Labels) {
			t.Errorf("the Job's pod carries the Deployment's selector %v", d.Selector.MatchLabels)
		}

		claim := func(p podSpec) string {
			for _, v := range p.Volumes {
				if v.PersistentVolumeClaim != nil {
					return v.PersistentVolumeClaim.ClaimName
				}
			}
			return ""
		}
		if claim(pod) == "" || claim(pod) != claim(d.Template.Spec) {
			t.Errorf("the Job mounts claim %q, the fleet service %q: want the same one", claim(pod), claim(d.Template.Spec))
		}
		fleetd := fleetdContainer(t, d.Template.Spec)
		for _, name := range []string{"FLEETD_DB", "XDG_CONFIG_HOME"} {
			if env(c, name) == "" || env(c, name) != env(fleetd, name) {
				t.Errorf("the Job's %s = %q, the fleet service's %q: want the same", name, env(c, name), env(fleetd, name))
			}
		}
		if ref := envFrom(c, "ADMIN_EMAIL"); ref == nil || ref.ConfigMapKeyRef == nil {
			t.Error("the Job takes ADMIN_EMAIL from no ConfigMap")
		}
	})
}

func TestTheCAIsValidForTenYearsAndRenewedSixtyDaysAhead(t *testing.T) {
	forEachOverlay(t, func(t *testing.T, objs []object) {
		var ca *certificateSpec
		for _, o := range ofKind(objs, "Certificate") {
			if s := spec[certificateSpec](t, o); s.IsCA {
				if ca != nil {
					t.Fatal("the manifests hold more than one CA Certificate")
				}
				ca = &s
			}
		}
		if ca == nil {
			t.Fatal("the manifests hold no CA Certificate")
		}
		if ca.Duration != "87600h" || ca.RenewBefore != "1440h" {
			t.Errorf("the CA's duration %q and renewBefore %q, want 87600h and 1440h", ca.Duration, ca.RenewBefore)
		}
		if ca.PrivateKey == nil || ca.PrivateKey.Algorithm != "ECDSA" || ca.PrivateKey.Size != 256 {
			t.Errorf("the CA's private key is %+v, want ECDSA 256", ca.PrivateKey)
		}
		if ca.SecretName != caSecretName(t, objs) {
			t.Errorf("the CA writes the Secret %q, which the CA issuer does not read", ca.SecretName)
		}
		issuer := find(objs, "Issuer", ca.IssuerRef.Name)
		if issuer == nil || spec[issuerSpec](t, *issuer).SelfSigned == nil {
			t.Errorf("the CA is not issued by a self-signed Issuer of the manifests: issuerRef %+v", ca.IssuerRef)
		}
	})
}

func TestAnotherImageChangesTheDeploymentAndLeavesTheBootstrapJobAsItWas(t *testing.T) {
	kubeTool(t)
	before := render(t, writeE2EOverlay(t, t.TempDir(), renderValues))
	upgraded := clone(renderValues)
	upgraded[imageEnv] = "ghcr.io/render/fleetd:upgraded"
	after := render(t, writeE2EOverlay(t, t.TempDir(), upgraded))

	if len(before) != len(after) {
		t.Fatalf("the manifests hold %d objects before and %d after", len(before), len(after))
	}
	for _, o := range before {
		o2 := find(after, o.Kind, o.Metadata.Name)
		if o2 == nil {
			t.Errorf("%s/%s is gone with another image", o.Kind, o.Metadata.Name)
			continue
		}
		changed := !bytes.Equal(o.raw, o2.raw)
		runsFleetd := o.Kind == "Deployment" && (o.Metadata.Name == deploymentName || o.Metadata.Name == brokerName)
		if runsFleetd != changed {
			t.Errorf("%s/%s changed = %v with another image; want only the two Deployments that run it changed", o.Kind, o.Metadata.Name, changed)
		}
	}
	if find(before, "Deployment", registryName) == nil {
		t.Errorf("the manifests hold no Deployment %s, which another image of the fleet service leaves as it was", registryName)
	}
	for _, name := range []string{deploymentName, brokerName} {
		if got := fleetdContainer(t, spec[deploymentSpec](t, named(t, after, "Deployment", name)).Template.Spec).Image; got != upgraded[imageEnv] {
			t.Errorf("the Deployment %s runs %q, want %q", name, got, upgraded[imageEnv])
		}
	}
	if got := fleetdContainer(t, spec[jobSpec](t, one(t, after, "Job")).Template.Spec).Image; got != renderValues[bootstrapImageEnv] {
		t.Errorf("the Job runs %q, want %q", got, renderValues[bootstrapImageEnv])
	}
}

func TestOverlaysSetTheNamespaceImageAdminEmailAndRouteHost(t *testing.T) {
	kubeTool(t)
	t.Run("example", func(t *testing.T) {
		objs := render(t, filepath.Join(testutil.RepoRoot(t), "deploy", "openshift", "overlays", "example"))
		ns := objs[0].Metadata.Namespace
		if ns == "" {
			t.Fatal("the example overlay sets no namespace")
		}
		assertOverlayValues(t, objs, map[string]string{namespaceEnv: ns})
	})
	t.Run("e2e", func(t *testing.T) {
		objs := render(t, writeE2EOverlay(t, t.TempDir(), renderValues))
		assertOverlayValues(t, objs, renderValues)
	})
	t.Run("e2e without a value", func(t *testing.T) {
		values := clone(renderValues)
		delete(values, routeHostEnv)
		if _, err := expandE2EOverlay(testutil.RepoRoot(t), t.TempDir(), values); err == nil || !strings.Contains(err.Error(), routeHostEnv) {
			t.Errorf("expanding the e2e overlay without %s: error %v, want one naming it", routeHostEnv, err)
		}
	})
}

// assertOverlayValues checks that the overlay's values reached the objects:
// the namespace of every object, the images, the admin email of the Job, the
// route's host, and the host of the broker's route everywhere it is told. A
// value want leaves out is only checked to be set.
func assertOverlayValues(t *testing.T, objs []object, want map[string]string) {
	t.Helper()
	for _, o := range objs {
		if o.Metadata.Namespace != want[namespaceEnv] {
			t.Errorf("%s/%s is in namespace %q, want %q", o.Kind, o.Metadata.Name, o.Metadata.Namespace, want[namespaceEnv])
		}
	}
	check := func(what, got, key string) {
		t.Helper()
		if w, ok := want[key]; ok && got != w {
			t.Errorf("%s = %q, want %q", what, got, w)
		}
		if got == "" {
			t.Errorf("%s is not set", what)
		}
	}
	deployment := fleetdContainer(t, spec[deploymentSpec](t, named(t, objs, "Deployment", deploymentName)).Template.Spec)
	broker := fleetdContainer(t, spec[deploymentSpec](t, named(t, objs, "Deployment", brokerName)).Template.Spec)
	job := fleetdContainer(t, spec[jobSpec](t, one(t, objs, "Job")).Template.Spec)
	for what, image := range map[string]string{"the Deployment's image": deployment.Image, "the broker's image": broker.Image, "the Job's image": job.Image} {
		if !strings.Contains(image, "/") {
			t.Errorf("%s is %q: the overlay names no image in a registry", what, image)
		}
	}
	check("the Deployment's image", deployment.Image, imageEnv)
	check("the broker's image", broker.Image, imageEnv)
	check("the Job's image", job.Image, bootstrapImageEnv)

	ref := envFrom(job, "ADMIN_EMAIL")
	if ref == nil || ref.ConfigMapKeyRef == nil {
		t.Fatal("the Job takes ADMIN_EMAIL from no ConfigMap")
	}
	cm := find(objs, "ConfigMap", ref.ConfigMapKeyRef.Name)
	if cm == nil {
		t.Fatalf("the Job's ADMIN_EMAIL names the ConfigMap %q, which the manifests do not hold", ref.ConfigMapKeyRef.Name)
	}
	check("ADMIN_EMAIL", cm.Data[ref.ConfigMapKeyRef.Key], adminEmailEnv)

	route := spec[routeSpec](t, named(t, objs, "Route", routeName))
	check("the route's host", route.Host, routeHostEnv)

	// The overlay names the host of the broker's route once, at the route;
	// the broker's certificate and the address the fleet service tells the
	// devices follow it.
	brokerRoute := spec[routeSpec](t, named(t, objs, "Route", brokerName))
	check("the host of the broker's route", brokerRoute.Host, brokerRouteHostEnv)
	if brokerRoute.Host == route.Host {
		t.Errorf("the two routes share the host %q", route.Host)
	}
	if names := spec[certificateSpec](t, named(t, objs, "Certificate", brokerName)).DNSNames; !slices.Equal(names, []string{brokerName, brokerRoute.Host}) {
		t.Errorf("the broker's certificate names %v, want the Service %s and the route's host %s", names, brokerName, brokerRoute.Host)
	}
	if got, want := expandedEnv(deployment, "FLEETD_BROKER_PUBLIC_URL"), "tls://"+brokerRoute.Host+":443"; got != want {
		t.Errorf("FLEETD_BROKER_PUBLIC_URL = %q, want %q", got, want)
	}

	// The registry front: its image, the hosts of its two routes, and the
	// certificate of the credential route, which follows that route's host.
	front := containerNamed(t, spec[deploymentSpec](t, named(t, objs, "Deployment", registryName)).Template.Spec, registryName)
	if !strings.Contains(front.Image, "/") {
		t.Errorf("the registry front's image is %q: the overlay names no image in a registry", front.Image)
	}
	check("the registry front's image", front.Image, registryImageEnv)
	registryRoute := spec[routeSpec](t, named(t, objs, "Route", registryName))
	credentialRoute := spec[routeSpec](t, named(t, objs, "Route", registryCredentialName))
	check("the host of the registry front's route", registryRoute.Host, registryRouteHostEnv)
	check("the host of the registry front's credential route", credentialRoute.Host, registryCredentialRouteHostEnv)
	hosts := []string{route.Host, brokerRoute.Host, registryRoute.Host, credentialRoute.Host}
	if slices.Sort(hosts); len(slices.Compact(hosts)) != 4 {
		t.Errorf("the four routes do not have four hosts: %v", hosts)
	}
	if names := spec[certificateSpec](t, named(t, objs, "Certificate", registryCredentialName)).DNSNames; !slices.Equal(names, []string{credentialRoute.Host}) {
		t.Errorf("the certificate of the front's credential endpoint names %v, want the host of its route, %s", names, credentialRoute.Host)
	}
	// The fleet service names the front to the devices by the hosts of the
	// front's two routes, each set once, at the route.
	if got, want := expandedEnv(deployment, "FLEETD_REGISTRY_PUBLIC_URL"), "https://"+registryRoute.Host; got != want {
		t.Errorf("FLEETD_REGISTRY_PUBLIC_URL = %q, want %q", got, want)
	}
	if got, want := expandedEnv(deployment, "FLEETD_REGISTRY_CREDENTIAL_URL"), "https://"+credentialRoute.Host+":443"; got != want {
		t.Errorf("FLEETD_REGISTRY_CREDENTIAL_URL = %q, want %q", got, want)
	}
	if got, want := env(front, "FLEETREG_BROKER_URL"), "tls://"+brokerName+":8883"; got != want {
		t.Errorf("FLEETREG_BROKER_URL = %q, want %q", got, want)
	}
}

func TestMakeE2EOpenShiftRefusesWithoutANamespace(t *testing.T) {
	stdout, stderr, exit := testutil.RunMake(t, testutil.MakeEnv(makeSettings), renderTimeout, "-n", "e2e-openshift")
	if exit == 0 {
		t.Fatalf("make -n e2e-openshift without %s exit = 0, want non-zero; stdout: %s", namespaceEnv, stdout)
	}
	if !strings.Contains(stderr, namespaceEnv) {
		t.Errorf("stderr does not name %s: %s", namespaceEnv, stderr)
	}
	if strings.Contains(stdout, "go test") {
		t.Errorf("make -n e2e-openshift without %s lists the tests:\n%s", namespaceEnv, stdout)
	}
}

func TestMakeE2EOpenShiftBuildsFleetctlAndRunsTheClusterChecks(t *testing.T) {
	stdout, stderr, exit := testutil.RunMake(t, testutil.MakeEnv(makeSettings, namespaceEnv+"=acme"), renderTimeout, "-n", "e2e-openshift")
	if exit != 0 {
		t.Fatalf("make -n e2e-openshift exit = %d, want 0; stderr: %s", exit, stderr)
	}
	build, test := -1, -1
	// A recipe line continued with a backslash is one command.
	commands := strings.Split(strings.ReplaceAll(stdout, "\\\n", " "), "\n")
	for i, line := range commands {
		switch {
		case strings.Contains(line, "go build") && strings.Contains(line, "./cmd/fleetctl"):
			build = i
			if !strings.Contains(line, "cli.TokenPrefix=fleetctl") {
				t.Errorf("fleetctl is not built with the Makefile's FLEETCTL_LDFLAGS: %s", line)
			}
		case strings.Contains(line, "go test ./test/e2e/"):
			test = i
			for _, flag := range []string{"-count=1", "-v", "-timeout 30m"} {
				if !strings.Contains(line, flag) {
					t.Errorf("the tests run without %s: %s", flag, line)
				}
			}
			if !strings.Contains(line, fleetctlEnv+"=") {
				t.Errorf("the tests are not given the fleetctl it built in %s: %s", fleetctlEnv, line)
			}
		}
	}
	if build < 0 || test < 0 || build > test {
		t.Errorf("make -n e2e-openshift does not build fleetctl and then run ./test/e2e/:\n%s", stdout)
	}
}

// ---------------------------------------------------------------------------
// The manifests on a cluster.
// ---------------------------------------------------------------------------

// TestAnOperatorDeploysTheFleetServiceAndEnrollsADeviceUnderCertManagersCA
// runs the whole deployment once, with nothing mocked: the pushed image, the
// manifests applied to the namespace, cert-manager, the router's edge route,
// the volume and fleetctl. It comes before the checks that apply again or
// delete the pod, so that it sees the deployment as the first apply left it.
func TestAnOperatorDeploysTheFleetServiceAndEnrollsADeviceUnderCertManagersCA(t *testing.T) {
	d := onCluster(t)

	if d.ReadyAfter > readyWithin {
		t.Errorf("the fleet service answered /readyz %s after the apply, want within %s", d.ReadyAfter.Round(time.Second), readyWithin)
	}

	// The operator reaches the fleet service at the route's host with the CA
	// file and the admin token read from their Secrets.
	d.mustFleetctl(t, d.AdminToken, "version")
	var shown struct {
		Certificates []struct {
			PEM string `json:"pem"`
		} `json:"certificates"`
	}
	testutil.DecodeOneJSON(t, d.mustFleetctl(t, d.AdminToken, "ca", "show"), &shown)
	ca := parseOneCertificate(t, d.CAPEM)
	if len(shown.Certificates) != 1 || !bytes.Equal(parseOneCertificate(t, []byte(shown.Certificates[0].PEM)).Raw, ca.Raw) {
		t.Fatalf("fleetctl ca show printed %d certificates, want the one CA of the Secret %s", len(shown.Certificates), caSecret)
	}

	// The operator creates a device type and issues an enrollment token; a
	// device asks to enroll with it.
	deviceType := "e2e-" + randomHex(t, 4)
	typeFile := filepath.Join(t.TempDir(), "device-type.json")
	if err := os.WriteFile(typeFile, []byte(`{"name": "`+deviceType+`", "os_image_repository": "ghcr.io/fleetd-e2e/os", "architecture": "aarch64"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	d.mustFleetctl(t, d.AdminToken, "device-type", "create", typeFile)
	var issued struct {
		Items []struct {
			Token string `json:"token"`
		} `json:"items"`
	}
	testutil.DecodeOneJSON(t, d.mustFleetctl(t, d.AdminToken, "enrollment", "token", "create"), &issued)
	if len(issued.Items) != 1 || issued.Items[0].Token == "" {
		t.Fatalf("fleetctl enrollment token create issued %d tokens, want 1", len(issued.Items))
	}

	did := randomHex(t, 16)
	key := d.requestEnrollment(t, issued.Items[0].Token, did, deviceType)

	// The operator approves; the fleet service has cert-manager sign the
	// device's certificate and answers it to the device.
	d.mustFleetctl(t, d.AdminToken, "enrollment", "approve", did)
	state, certificate, _ := d.enrollmentOutcome(t, key, did)
	if state != "approved" {
		t.Fatalf("the device's outcome is %q, want Approved", state)
	}
	cert := parseOneCertificate(t, []byte(certificate))
	if cert.Subject.CommonName != did {
		t.Errorf("the device's certificate has the common name %q, want the DID %s", cert.Subject.CommonName, did)
	}
	if v := cert.NotAfter.Sub(cert.NotBefore); v < 365*24*time.Hour-time.Hour || v > 365*24*time.Hour+time.Hour {
		t.Errorf("the device's certificate is valid for %s, want 365 days", v)
	}
	if _, err := cert.Verify(x509.VerifyOptions{Roots: pool(t, d.CAPEM), KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		t.Errorf("the device's certificate does not verify for client authentication against the CA: %v", err)
	}

	// cert-manager keeps the requests of its own Certificates, the CA's and
	// the route's; the fleet service leaves none of the device's.
	var left []object
	for _, r := range d.list(t, "certificaterequests.cert-manager.io") {
		if r.Metadata.Annotations[certificateNameAnnotation] == "" {
			left = append(left, r)
		}
	}
	if len(left) != 0 {
		t.Errorf("%d CertificateRequests of the fleet service are left in %s, want none: %v", len(left), d.Namespace, names(left))
	}
	if secret := d.get(t, "secret", adminTokenSecret); len(secret.Data) != 1 || secret.Data[adminTokenKey] == "" {
		t.Errorf("the Secret %s holds the keys %v, want %s alone", adminTokenSecret, keysOf(secret.Data), adminTokenKey)
	}
	var job struct {
		Succeeded int `json:"succeeded"`
	}
	if err := json.Unmarshal(d.get(t, "job", jobName).Status, &job); err != nil || job.Succeeded != 1 {
		t.Errorf("the Job %s: %s, want it completed once", jobName, jobRun(t, d.get(t, "job", jobName)))
	}
}

func TestTheBrokerAdmitsTheFleetServiceThroughItsServiceAndADeviceThroughItsRoute(t *testing.T) {
	d := onCluster(t)
	host := d.Values[brokerRouteHostEnv]

	if pods := d.pods(t, brokerPodSelector); len(pods) != 1 || !conditionTrue(t, pods[0], "Ready") {
		t.Fatalf("the broker runs the pods %v, want one that is ready", names(pods))
	}
	// The fleet service reaches the broker through the Service, with the
	// client certificate cert-manager issued it.
	d.waitLogged(t, deploymentName, "broker-connected", readyWithin)
	d.waitLogged(t, brokerName, `"common_name":"fleet-service"`, readyWithin)

	// A device is told the route's host on the router's port, and the
	// certificate it is answered is its way in.
	did, key := d.approveNewDevice(t)
	state, certificate, brokerURL := d.enrollmentOutcome(t, key, did)
	if state != "approved" {
		t.Fatalf("the device's outcome is %q, want Approved", state)
	}
	if want := "tls://" + host + ":443"; brokerURL != want {
		t.Errorf("the device's outcome names the broker %q, want %q", brokerURL, want)
	}
	block, _ := pem.Decode([]byte(certificate))
	if block == nil {
		t.Fatalf("the device's outcome holds no certificate: %q", certificate)
	}
	device := &tls.Certificate{Certificate: [][]byte{block.Bytes}, PrivateKey: key}

	// The router passes the device's TLS through to the broker by the name
	// the device asks for: the broker answers with its own certificate,
	// which names the route's host, and reads the device's.
	var code byte
	var err error
	for deadline := time.Now().Add(readyWithin); ; time.Sleep(2 * time.Second) {
		code, err = d.connectToBroker(t, host, device)
		if (err == nil && code == 0) || time.Now().After(deadline) {
			break
		}
	}
	if err != nil || code != 0 {
		t.Fatalf("the device's connection to %s:443: CONNACK reason 0x%02X, error %v; want success", host, code, err)
	}
	d.waitLogged(t, brokerName, `"did":"`+did+`"`, time.Minute)

	// Without a certificate nobody gets in through the route.
	if code, err := d.connectToBroker(t, host, nil); err == nil && code == 0 {
		t.Errorf("the broker admitted a client without a certificate through the route")
	}
}

// internalRegistry is the address of OpenShift's internal registry inside
// the cluster: a registry with a port, under the cluster's service CA.
const internalRegistry = "image-registry.openshift-image-registry.svc:5000"

// internalSourceImage is the public image the check imports into the
// internal registry.
const internalSourceImage = "quay.io/libpod/alpine:latest"

func TestADeviceIsServedAnImageOfTheInternalRegistryThroughTheRegistryFront(t *testing.T) {
	d := onCluster(t)

	// The operator imports an image into an ImageStream of the namespace,
	// and gives the front a token that may pull it from the internal
	// registry.
	stream := "e2e-" + randomHex(t, 4)
	t.Cleanup(func() {
		_, _, _ = ocRun(t, "", nil, "delete", "imagestream", stream, "-n", d.Namespace, "--ignore-not-found")
	})
	d.oc(t, "import-image", stream+":latest", "--from="+internalSourceImage, "--confirm", "--reference-policy=local")
	digest := strings.TrimSpace(d.oc(t, "get", "istag", stream+":latest", "-o", "jsonpath={.image.metadata.name}"))
	if !strings.HasPrefix(digest, "sha256:") {
		t.Fatalf("the image stream tag %s:latest names the image %q, want a sha256 digest", stream, digest)
	}
	d.giveFrontAnInternalRegistryPuller(t)

	// A device is enrolled, and its fleet's release names the image by the
	// internal registry's address.
	did, key, deviceType := d.approveNewDeviceOfType(t)
	state, certificate, _ := d.enrollmentOutcome(t, key, did)
	if state != "approved" {
		t.Fatalf("the device's outcome is %q, want Approved", state)
	}
	block, _ := pem.Decode([]byte(certificate))
	if block == nil {
		t.Fatalf("the device's outcome holds no certificate: %q", certificate)
	}
	device := tls.Certificate{Certificate: [][]byte{block.Bytes}, PrivateKey: key}
	release, fleet := "e2e-"+randomHex(t, 4), "e2e-"+randomHex(t, 4)
	d.mustFleetctl(t, d.AdminToken, "release", "create", writeJSON(t, map[string]any{
		"name": release, "device_type": deviceType, "os_image_digest": "sha256:" + strings.Repeat("a", 64),
		"apps": []map[string]any{{"name": "app", "class": "independent", "activation": "restart",
			"image":        internalRegistry + "/" + d.Namespace + "/" + stream + "@" + digest,
			"config_files": []map[string]any{{"path": "/etc/app/config.toml", "content": "x = 1\n"}}}},
	}))
	d.mustFleetctl(t, d.AdminToken, "fleet", "create", writeJSON(t, map[string]any{"name": fleet, "device_type": deviceType, "release": release}))

	// The device is given the image by the front's registry route and its
	// path alone.
	registryHost := d.Values[registryRouteHostEnv]
	if got, want := d.deliveredAppImage(t, did, device), registryHost+"/"+d.Namespace+"/"+stream+"@"+digest; got != want {
		t.Errorf("the device's desired state names the app's image %q, want %q", got, want)
	}

	// It fetches the image's manifest through the registry route, by its
	// path, with the pull credential it asks the front for.
	username, password := d.pullCredential(t, device)
	path := "/v2/" + d.Namespace + "/" + stream + "/manifests/" + digest
	status, manifest := d.throughFront(t, path, username, password)
	if status != http.StatusOK {
		t.Fatalf("GET %s through the front: status %d, body %s; want 200", path, status, manifest)
	}
	if got := fmt.Sprintf("sha256:%x", sha256.Sum256(manifest)); got != digest {
		t.Errorf("the front answered a manifest of the digest %s, want %s", got, digest)
	}
}

// writeJSON writes object as JSON into a file of its own and returns its
// path.
func writeJSON(t *testing.T, object any) string {
	t.Helper()
	raw, err := json.Marshal(object)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "object.json")
	if err := os.WriteFile(file, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

// giveFrontAnInternalRegistryPuller has a new service account of the
// namespace pull images from it, puts its token into the upstream credential
// file of the front for the internal registry, and starts the front anew to
// read it. The service account, its RoleBinding and its token's Secret, all
// named after it, are deleted when the test ends.
func (d *deployment) giveFrontAnInternalRegistryPuller(t *testing.T) {
	t.Helper()
	puller := "fleetreg-puller-" + randomHex(t, 4)
	t.Cleanup(func() {
		_, _, _ = ocRun(t, "", nil, "delete", "rolebinding/"+puller, "secret/"+puller, "serviceaccount/"+puller,
			"-n", d.Namespace, "--ignore-not-found")
	})
	d.oc(t, "create", "serviceaccount", puller)
	d.oc(t, "create", "rolebinding", puller, "--clusterrole=system:image-puller", "--serviceaccount="+d.Namespace+":"+puller)
	tokenSecret := filepath.Join(t.TempDir(), "token-secret.yaml")
	if err := os.WriteFile(tokenSecret, []byte("apiVersion: v1\nkind: Secret\nmetadata:\n  name: "+puller+"\n  annotations:\n    kubernetes.io/service-account.name: "+puller+"\ntype: kubernetes.io/service-account-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	d.oc(t, "create", "-f", tokenSecret)
	var token string
	for deadline := time.Now().Add(readyWithin); token == ""; time.Sleep(2 * time.Second) {
		token = strings.TrimSpace(d.oc(t, "get", "secret", puller, "-o", "jsonpath={.data.token}"))
		if token == "" && time.Now().After(deadline) {
			t.Fatalf("the Secret %s holds no token after %s", puller, readyWithin)
		}
	}
	password, err := base64.StdEncoding.DecodeString(token)
	if err != nil {
		t.Fatalf("decode the token of the Secret %s: %v", puller, err)
	}
	credentials := writeJSON(t, map[string]any{"registries": map[string]any{
		internalRegistry: map[string]string{"username": puller, "password": string(password)},
	}})
	d.oc(t, "set", "data", "secret/"+registryUpstreamSecret, "--from-file=credentials.json="+credentials)
	d.oc(t, "rollout", "restart", "deployment/"+registryName)
	d.oc(t, "rollout", "status", "deployment/"+registryName, "--timeout="+readyWithin.String())
}

// pullCredential asks the front's credential route for a pull credential
// with the device's certificate, and returns it.
func (d *deployment) pullCredential(t *testing.T, device tls.Certificate) (username, password string) {
	t.Helper()
	host := d.Values[registryCredentialRouteHostEnv]
	client := &http.Client{Timeout: httpTimeout, Transport: &http.Transport{TLSClientConfig: &tls.Config{
		RootCAs: pool(t, d.CAPEM), ServerName: host, Certificates: []tls.Certificate{device},
	}}}
	resp, err := client.Post("https://"+host+"/credential", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /credential: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var issued struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &issued) != nil || issued.Password == "" {
		t.Fatalf("POST /credential: status %d, body %s; want 200 with a credential", resp.StatusCode, body)
	}
	return issued.Username, issued.Password
}

// throughFront sends GET path to the front's registry route with the pull
// credential, until it answers 200 or readyWithin has passed: the front
// reads the device's images from the broker once the fleet service has
// worked the fleet out. It returns the last status and body.
func (d *deployment) throughFront(t *testing.T, path, username, password string) (int, []byte) {
	t.Helper()
	host := d.Values[registryRouteHostEnv]
	client := &http.Client{Timeout: httpTimeout, Transport: &http.Transport{TLSClientConfig: &tls.Config{
		RootCAs: d.routerRoots(t), ServerName: host,
	}}}
	var status int
	var body []byte
	for deadline := time.Now().Add(readyWithin); ; time.Sleep(2 * time.Second) {
		req, err := http.NewRequest(http.MethodGet, "https://"+host+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.SetBasicAuth(username, password)
		if resp, err := client.Do(req); err == nil {
			status = resp.StatusCode
			body, _ = io.ReadAll(resp.Body)
			resp.Body.Close()
		}
		if status == http.StatusOK || time.Now().After(deadline) {
			return status, body
		}
	}
}

// deliveredAppImage connects to the broker through its route as the device
// did, with its certificate, asks for its desired state as the app agent
// does, and returns the image of its first app.
func (d *deployment) deliveredAppImage(t *testing.T, did string, device tls.Certificate) string {
	t.Helper()
	host := d.Values[brokerRouteHostEnv]
	received := make(chan *paho.Publish, 64)
	config := paho.ClientConfig{OnPublishReceived: []func(paho.PublishReceived) (bool, error){
		func(r paho.PublishReceived) (bool, error) {
			select {
			case received <- r.Packet:
			default:
			}
			return true, nil
		},
	}}
	tlsConfig := &tls.Config{RootCAs: pool(t, d.CAPEM), ServerName: host, Certificates: []tls.Certificate{device}}
	var client *paho.Client
	// The broker admits the device once the fleet service has told it of it.
	for deadline := time.Now().Add(readyWithin); client == nil; time.Sleep(2 * time.Second) {
		var err error
		client, _, err = fleetdtest.ConnectMQTT(net.JoinHostPort(host, "443"), tlsConfig, httpTimeout,
			&paho.Connect{ClientID: "e2e-" + randomHex(t, 4), KeepAlive: 30, CleanStart: true}, config)
		if err != nil && time.Now().After(deadline) {
			t.Fatalf("the broker did not admit the device %s through %s:443: %v", did, host, err)
		}
	}
	defer func() { _ = client.Disconnect(&paho.Disconnect{}) }()
	ctx, cancel := context.WithTimeout(context.Background(), readyWithin)
	defer cancel()
	if _, err := client.Subscribe(ctx, &paho.Subscribe{Subscriptions: []paho.SubscribeOptions{{Topic: "fleet/" + did, QoS: 1}}}); err != nil {
		t.Fatalf("the device subscribes to fleet/%s: %v", did, err)
	}
	// The fleet may not be worked out yet: ask until the answer names an app.
	for deadline := time.Now().Add(readyWithin); ; time.Sleep(2 * time.Second) {
		request, id := fleetdtest.DesiredStateRequest(did)
		if _, err := client.Publish(ctx, request); err != nil {
			t.Fatalf("the device asks for its desired state: %v", err)
		}
		var state struct {
			Apps []struct {
				Image *string `json:"image"`
			} `json:"apps"`
		}
	answer:
		for wait := time.After(httpTimeout); ; {
			select {
			case p := <-received:
				if fleetdtest.UserProperty(p, "2") == "up-res.v1" && bytes.Equal(p.Properties.CorrelationData, id[:]) {
					_ = json.Unmarshal(p.Payload, &state)
					break answer
				}
			case <-wait:
				break answer
			}
		}
		if len(state.Apps) > 0 && state.Apps[0].Image != nil {
			return *state.Apps[0].Image
		}
		if time.Now().After(deadline) {
			t.Fatalf("the device's desired state names no app within %s", readyWithin)
		}
	}
}

// routerRoots are the roots a client trusts the cluster's router with: the
// system's, and the router's own CA where the cluster publishes it, as on a
// cluster whose ingress certificate no public CA signed.
func (d *deployment) routerRoots(t *testing.T) *x509.CertPool {
	t.Helper()
	roots, err := x509.SystemCertPool()
	if err != nil || roots == nil {
		roots = x509.NewCertPool()
	}
	if bundle, _, exit := ocRun(t, "", nil, "get", "configmap", "default-ingress-cert", "-n", "openshift-config-managed",
		"-o", `jsonpath={.data.ca-bundle\.crt}`); exit == 0 {
		roots.AppendCertsFromPEM([]byte(bundle))
	}
	return roots
}

func TestEveryPodIsAdmittedUnderRestrictedV2(t *testing.T) {
	d := onCluster(t)
	pods := d.pods(t, fleetdPodSelector)
	components := map[string]bool{}
	for _, p := range pods {
		components[p.Metadata.Labels["app.kubernetes.io/component"]] = true
		if scc := p.Metadata.Annotations["openshift.io/scc"]; scc != "restricted-v2" {
			t.Errorf("pod %s runs under scc %q, want restricted-v2", p.Metadata.Name, scc)
		}
	}
	if !components["server"] || !components["broker"] || !components["bootstrap"] {
		t.Errorf("found pods of %v, want the fleet service's, the broker's and the Job's", components)
	}
}

func TestTheFleetServiceIsPublishedOnlyThroughItsServiceAndAnEdgeRouteOnTheCluster(t *testing.T) {
	d := onCluster(t)
	objs := d.list(t, "services,routes,deployments")
	assertPublishedOnlyThroughAnEdgeRoute(t, objs)
	for _, p := range d.pods(t, serverPodSelector) {
		ps := spec[podSpec](t, p)
		if ps.HostNetwork {
			t.Errorf("pod %s uses the host's network", p.Metadata.Name)
		}
		for _, c := range ps.Containers {
			for _, port := range c.Ports {
				if port.HostPort != 0 {
					t.Errorf("pod %s publishes host port %d", p.Metadata.Name, port.HostPort)
				}
			}
		}
	}
}

func TestTheServiceAccountMayOnlyAskForDeviceCertificatesAndForItsCertificatesAndItsRouteAnewOnTheCluster(t *testing.T) {
	d := onCluster(t)
	as := "system:serviceaccount:" + d.Namespace + ":" + serviceAccountName
	other := "default"
	if d.Namespace == other {
		other = "openshift"
	}
	const certificates = "certificates.cert-manager.io"
	for _, tt := range []struct {
		verb, resource, namespace string
		// subresource is the subresource asked about, "" for the resource
		// itself.
		subresource string
		want        bool
	}{
		{"create", "certificaterequests.cert-manager.io", d.Namespace, "", true},
		{"get", "certificaterequests.cert-manager.io", d.Namespace, "", true},
		{"delete", "certificaterequests.cert-manager.io", d.Namespace, "", true},
		{"list", "certificaterequests.cert-manager.io", d.Namespace, "", false},
		{"update", "certificaterequests.cert-manager.io", d.Namespace, "", false},
		{"create", "certificaterequests.cert-manager.io", other, "", false},
		{"get", "secrets", d.Namespace, "", false},
		{"list", "pods", d.Namespace, "", false},
		{"get", "issuers.cert-manager.io", d.Namespace, "", false},
		{"create", certificates, d.Namespace, "", false},
		{"list", certificates, d.Namespace, "", false},
		// Its own three Certificates it may read and have issued anew, which
		// is an update of their status, and nothing else of any Certificate.
		{"get", certificates + "/" + brokerName, d.Namespace, "", true},
		{"get", certificates + "/" + brokerClientCertificate, d.Namespace, "", true},
		{"get", certificates + "/" + routeCertificateName, d.Namespace, "", true},
		{"update", certificates + "/" + brokerName, d.Namespace, "status", true},
		{"update", certificates + "/" + brokerClientCertificate, d.Namespace, "status", true},
		{"update", certificates + "/" + routeCertificateName, d.Namespace, "status", true},
		// Its route it may read and update, and no other route.
		{"get", "routes.route.openshift.io/" + routeName, d.Namespace, "", true},
		{"update", "routes.route.openshift.io/" + routeName, d.Namespace, "", true},
		{"patch", "routes.route.openshift.io/" + routeName, d.Namespace, "", false},
		{"delete", "routes.route.openshift.io/" + routeName, d.Namespace, "", false},
		{"update", "routes.route.openshift.io/" + brokerName, d.Namespace, "", false},
		{"list", "routes.route.openshift.io", d.Namespace, "", false},
		{"update", certificates + "/" + brokerName, d.Namespace, "", false},
		{"patch", certificates + "/" + brokerName, d.Namespace, "status", false},
		{"delete", certificates + "/" + brokerName, d.Namespace, "", false},
		{"get", certificates + "/" + caCertificateName, d.Namespace, "", false},
		{"update", certificates + "/" + caCertificateName, d.Namespace, "status", false},
		{"get", certificates + "/" + brokerName, other, "", false},
	} {
		what := tt.resource
		if tt.subresource != "" {
			what += " " + tt.subresource
		}
		t.Run(tt.verb+" "+what+" in "+tt.namespace, func(t *testing.T) {
			args := []string{"auth", "can-i", tt.verb, tt.resource, "-n", tt.namespace, "--as", as}
			if tt.subresource != "" {
				args = append(args, "--subresource="+tt.subresource)
			}
			stdout, stderr, exit := ocRun(t, "", nil, args...)
			got := strings.TrimSpace(stdout) == "yes"
			if exit != 0 && exit != 1 {
				t.Fatalf("oc auth can-i exit %d: %s", exit, stderr)
			}
			if got != tt.want {
				t.Errorf("%s may %s %s in %s: %v, want %v", serviceAccountName, tt.verb, what, tt.namespace, got, tt.want)
			}
		})
	}
	for _, p := range d.pods(t, serverPodSelector) {
		assertMountsNoCAKey(t, spec[podSpec](t, p), caSecret)
	}
}

func TestTheRouteServesACertificateUnderATenYearCARenewedSixtyDaysAhead(t *testing.T) {
	d := onCluster(t)
	caPEM := d.secretData(t, caSecret, "tls.crt")
	ca := parseOneCertificate(t, caPEM)

	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: httpTimeout}, "tcp", net.JoinHostPort(d.Host, "443"),
		&tls.Config{RootCAs: pool(t, caPEM), ServerName: d.Host})
	if err != nil {
		t.Fatalf("TLS handshake with %s trusting only the CA: %v", d.Host, err)
	}
	leaf := conn.ConnectionState().PeerCertificates[0]
	_ = conn.Close()
	if err := leaf.VerifyHostname(d.Host); err != nil {
		t.Errorf("the route's certificate does not name %s: %v", d.Host, err)
	}

	lifetime := ca.NotAfter.Sub(ca.NotBefore)
	if diff := lifetime - 87600*time.Hour; diff < -24*time.Hour || diff > 24*time.Hour {
		t.Errorf("the CA is valid for %s, want 10 years (87600h) within a day", lifetime)
	}
	if !ca.IsCA {
		t.Error("the CA's certificate is not a CA")
	}

	cert := d.get(t, "certificates.cert-manager.io", caCertificateName)
	s := spec[certificateSpec](t, cert)
	if renew, err := time.ParseDuration(s.RenewBefore); err != nil || renew != 1440*time.Hour {
		t.Errorf("the CA Certificate's renewBefore is %q, want 60 days (1440h)", s.RenewBefore)
	}
	if !conditionTrue(t, cert, "Ready") {
		t.Errorf("the CA Certificate is not Ready: %s", cert.Status)
	}
}

func TestPlainHTTPAtTheRouteGetsNoAnswerFromTheFleetService(t *testing.T) {
	d := onCluster(t)
	healthz := d.https(t, http.MethodGet, "/healthz")
	if healthz.status != http.StatusOK {
		t.Fatalf("GET https://%s/healthz answered %d, want 200", d.Host, healthz.status)
	}

	since := time.Now().Add(-5 * time.Second)
	plain := &http.Client{Timeout: httpTimeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if resp, err := plain.Get("http://" + d.Host + "/healthz"); err == nil {
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK && bytes.Equal(body, healthz.body) {
			t.Errorf("GET http://%s/healthz got the fleet service's answer: %d %s", d.Host, resp.StatusCode, body)
		}
	}

	// /healthz is not in the fleet service's log; a path that is not found
	// is. One sent over HTTPS shows that the log is read; the one sent over
	// plain HTTP must not be in it.
	marker := randomHex(t, 8)
	plainPath, controlPath := "/plain-http-"+marker, "/https-control-"+marker
	if resp, err := plain.Get("http://" + d.Host + plainPath); err == nil {
		_ = resp.Body.Close()
	}
	d.https(t, http.MethodGet, controlPath)
	var logs string
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(2 * time.Second) {
		logs = d.oc(t, "logs", "deployment/"+deploymentName, "--since-time="+since.UTC().Format(time.RFC3339))
		if strings.Contains(logs, controlPath) || time.Now().After(deadline) {
			break
		}
	}
	if !strings.Contains(logs, controlPath) {
		t.Fatalf("the request sent over HTTPS to %s is not in the fleet service's log:\n%s", controlPath, logs)
	}
	if strings.Contains(logs, plainPath) {
		t.Errorf("the request sent over plain HTTP reached the fleet service:\n%s", logs)
	}
}

func TestCAShowAnswersTheCACertificateOfTheCAsSecret(t *testing.T) {
	d := onCluster(t)
	stdout := d.mustFleetctl(t, d.AdminToken, "ca", "show")
	var shown struct {
		Certificates []struct {
			PEM string `json:"pem"`
		} `json:"certificates"`
	}
	testutil.DecodeOneJSON(t, stdout, &shown)
	if len(shown.Certificates) != 1 {
		t.Fatalf("fleetctl ca show printed %d certificates, want 1: %s", len(shown.Certificates), stdout)
	}
	want := d.secretData(t, caSecret, "ca.crt")
	if got := parseOneCertificate(t, []byte(shown.Certificates[0].PEM)); !bytes.Equal(got.Raw, parseOneCertificate(t, want).Raw) {
		t.Errorf("fleetctl ca show printed\n%s\nwant the ca.crt of the Secret %s:\n%s", shown.Certificates[0].PEM, caSecret, want)
	}
}

func TestApplyingAgainKeepsTheStateAndRunsTheJobOnce(t *testing.T) {
	d := onCluster(t)
	agent := d.createAgent(t)
	audit := d.auditIDs(t)
	job := d.get(t, "job", jobName)
	secret := d.get(t, "secret", adminTokenSecret)
	jobPods := names(d.pods(t, "batch.kubernetes.io/job-name="+jobName))

	assertKept := func(t *testing.T) {
		t.Helper()
		if got := d.secretData(t, adminTokenSecret, adminTokenKey); string(got) != d.AdminToken {
			t.Error("the Secret holds another admin token")
		}
		if s := d.get(t, "secret", adminTokenSecret); s.Metadata.UID != secret.Metadata.UID || s.Metadata.ResourceVersion != secret.Metadata.ResourceVersion {
			t.Errorf("the Secret %s was replaced or changed", adminTokenSecret)
		}
		j := d.get(t, "job", jobName)
		if j.Metadata.UID != job.Metadata.UID || jobRun(t, j) != jobRun(t, job) {
			t.Errorf("the Job changed: status %s, was %s", j.Status, job.Status)
		}
		if got := names(d.pods(t, "batch.kubernetes.io/job-name="+jobName)); !slices.Equal(got, jobPods) {
			t.Errorf("the Job's pods are %v, were %v: it ran again", got, jobPods)
		}
		d.assertAgentKept(t, agent, audit)
	}

	t.Run("unchanged", func(t *testing.T) {
		out := d.apply(t, d.Values)
		for _, line := range applyLines(out) {
			if !strings.HasSuffix(line, " unchanged") {
				t.Errorf("oc apply reports %q, want every object unchanged", line)
			}
			if strings.Contains(line, adminTokenSecret) {
				t.Errorf("oc apply touches the Secret %s: %q", adminTokenSecret, line)
			}
		}
		assertKept(t)
	})

	t.Run("with another image", func(t *testing.T) {
		image := d.runningImageDigest(t)
		if image == d.Values[imageEnv] {
			t.Fatalf("%s is the running image's digest %s: give the image by tag, so that its digest is another reference", imageEnv, image)
		}
		values := clone(d.Values)
		values[imageEnv] = image
		start := time.Now()
		out := d.apply(t, values)
		for _, line := range applyLines(out) {
			// The broker runs the fleet service's image, so both change.
			changed := !strings.HasSuffix(line, " unchanged")
			isDeployment := strings.HasPrefix(line, "deployment.apps/"+deploymentName+" ") || strings.HasPrefix(line, "deployment.apps/"+brokerName+" ")
			if isDeployment != changed {
				t.Errorf("oc apply reports %q; want only the two Deployments configured", line)
			}
		}
		d.Values = values
		d.waitReady(t, start, readyWithin)
		if got := d.pods(t, serverPodSelector); len(got) != 1 || fleetdContainer(t, spec[podSpec](t, got[0])).Image != image {
			t.Errorf("the fleet service does not run %s after the apply", image)
		}
		assertKept(t)
	})
}

func TestADeletedPodComesBackWithItsStateAndCA(t *testing.T) {
	d := onCluster(t)
	agent := d.createAgent(t)
	audit := d.auditIDs(t)
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(caFile, d.CAPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	old := d.pods(t, serverPodSelector)
	if len(old) != 1 {
		t.Fatalf("the fleet service runs %d pods, want 1", len(old))
	}
	start := time.Now()
	d.oc(t, "delete", "pod", old[0].Metadata.Name, "--wait=false")
	d.oc(t, "wait", "--for=delete", "pod/"+old[0].Metadata.Name, "--timeout="+readyWithin.String())
	d.waitReady(t, start, readyWithin)
	if now := d.pods(t, serverPodSelector); len(now) != 1 || now[0].Metadata.Name == old[0].Metadata.Name {
		t.Fatalf("the fleet service runs %v after deleting %s, want one new pod", names(now), old[0].Metadata.Name)
	}

	d.assertAgentKept(t, agent, audit)
	stdout, stderr, exit := d.fleetctlWithCA(t, caFile, d.secretAdminToken(t), "version")
	if exit != 0 {
		t.Errorf("fleetctl version with the CA file fetched before the delete exit %d; stdout %s; stderr %s", exit, stdout, stderr)
	}
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: httpTimeout}, "tcp", net.JoinHostPort(d.Host, "443"),
		&tls.Config{RootCAs: pool(t, d.CAPEM), ServerName: d.Host})
	if err != nil {
		t.Errorf("the route's certificate is not under the CA of before the delete: %v", err)
	} else {
		_ = conn.Close()
	}
}

// TestAfterTheCAIsReplacedAndTheOverlapEndedTheBrokerShowsAndAdmitsTheNewCAAlone
// replaces the CA on the cluster and waits out an overlap of two minutes. It
// is the last check on the shared deployment: after it the CA of the
// deployment is another than the one the checks before it read, and the
// route shows a certificate under the new one.
func TestAfterTheCAIsReplacedAndTheOverlapEndedTheBrokerShowsAndAdmitsTheNewCAAlone(t *testing.T) {
	d := onCluster(t)
	const (
		overlap = 2 * time.Minute
		// noticed bounds what the fleet service has five minutes for: to see
		// the new CA, and to have ended the overlap after its end.
		noticed = 5 * time.Minute
	)
	brokerHost := d.Values[brokerRouteHostEnv]
	eventually := func(limit time.Duration, check func() string) {
		t.Helper()
		for deadline := time.Now().Add(limit); ; time.Sleep(5 * time.Second) {
			what := check()
			if what == "" {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s within %s", what, limit)
			}
		}
	}
	// shownCA is what fleetctl ca show prints.
	type shownCA struct {
		Certificates []struct {
			PEM string `json:"pem"`
		} `json:"certificates"`
		Replacing bool `json:"replacing"`
		Overlap   *struct {
			StartedAt time.Time `json:"started_at"`
			EndsAt    time.Time `json:"ends_at"`
			OldCA     string    `json:"old_ca"`
			NewCA     string    `json:"new_ca"`
		} `json:"overlap"`
	}
	caShow := func() shownCA {
		t.Helper()
		var shown shownCA
		testutil.DecodeOneJSON(t, d.mustFleetctl(t, d.AdminToken, "ca", "show"), &shown)
		return shown
	}
	fingerprint := pki.Fingerprint
	deviceOf := func(did string, key *ecdsa.PrivateKey) (*tls.Certificate, *x509.Certificate) {
		t.Helper()
		state, certificate, _ := d.enrollmentOutcome(t, key, did)
		if state != "approved" {
			t.Fatalf("the device's outcome is %q, want Approved", state)
		}
		leaf := parseOneCertificate(t, []byte(certificate))
		return &tls.Certificate{Certificate: [][]byte{leaf.Raw}, PrivateKey: key}, leaf
	}

	// A device enrolled under the old CA, which never renews.
	did, key := d.approveNewDevice(t)
	left, _ := deviceOf(did, key)
	oldCA := parseOneCertificate(t, d.secretData(t, caSecret, "tls.crt"))

	// The fleet service is started with a short overlap in place of 30 days.
	started := time.Now()
	d.oc(t, "set", "env", "deployment/"+deploymentName, "FLEETD_CA_OVERLAP="+overlap.String())
	t.Cleanup(func() {
		_, _, _ = ocRun(t, "", nil, "set", "env", "deployment/"+deploymentName, "FLEETD_CA_OVERLAP-", "-n", d.Namespace)
	})
	d.oc(t, "rollout", "status", "deployment/"+deploymentName, "--timeout="+readyWithin.String())
	d.waitReady(t, started, readyWithin)

	// cert-manager replaces the CA: without its Secret it issues the CA's
	// Certificate anew, with a new key.
	d.oc(t, "delete", "secret", caSecret)
	var newCA *x509.Certificate
	var newCAPEM []byte
	eventually(noticed, func() string {
		stdout, _, exit := ocRun(t, "", nil, "get", "secret", caSecret, "-n", d.Namespace, "-o", "jsonpath={.data.tls\\.crt}")
		raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(stdout))
		if exit != 0 || err != nil || len(raw) == 0 {
			return "cert-manager did not write the Secret " + caSecret + " again"
		}
		if newCAPEM, newCA = raw, parseOneCertificate(t, raw); newCA.Equal(oldCA) {
			return "the Secret " + caSecret + " holds the CA it held before"
		}
		return ""
	})
	// The operator trusts the new CA beside the old one, as the overlap is
	// for: the route's certificate is issued anew under it once the overlap
	// ends.
	d.CAPEM = append(append([]byte{}, d.CAPEM...), newCAPEM...)
	if err := os.WriteFile(d.CAFile, d.CAPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	// Within five minutes the fleet service runs the overlap: both CAs, the
	// new one current, for as long as it was started with.
	eventually(noticed, func() string {
		if shown := caShow(); !shown.Replacing || shown.Overlap == nil {
			return "fleetctl ca show does not show an overlap after the CA was replaced"
		}
		return ""
	})
	during := caShow()
	if during.Overlap.OldCA != fingerprint(oldCA) || during.Overlap.NewCA != fingerprint(newCA) || len(during.Certificates) != 2 {
		t.Errorf("fleetctl ca show shows the overlap from %s to %s with %d certificates, want from the old CA %s to the new one %s with both",
			during.Overlap.OldCA, during.Overlap.NewCA, len(during.Certificates), fingerprint(oldCA), fingerprint(newCA))
	}
	if got := during.Overlap.EndsAt.Sub(during.Overlap.StartedAt); got != overlap {
		t.Errorf("the overlap lasts %s, want the %s of FLEETD_CA_OVERLAP", got, overlap)
	}

	// Within five minutes of its end the overlap is over and the new CA is
	// the only one.
	eventually(time.Until(during.Overlap.EndsAt)+noticed, func() string {
		if shown := caShow(); shown.Replacing || len(shown.Certificates) != 1 ||
			!parseOneCertificate(t, []byte(shown.Certificates[0].PEM)).Equal(newCA) {
			return "fleetctl ca show does not show the new CA alone after the overlap's end"
		}
		return ""
	})

	// The fleet service had cert-manager issue the broker's certificate and
	// its own anew: both are under the new CA.
	roots := pool(t, newCAPEM)
	for _, secret := range []string{brokerServerSecret, brokerClientSecret} {
		eventually(noticed, func() string {
			leaf := parseOneCertificate(t, d.secretData(t, secret, "tls.crt"))
			if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageAny}}); err != nil {
				return "the certificate of the Secret " + secret + " does not verify under the new CA: " + err.Error()
			}
			return ""
		})
	}
	// The broker shows its new certificate without a restart, once its
	// volume has the Secret, and refuses the device left under the old CA.
	pods := d.pods(t, brokerPodSelector)
	var reason byte
	eventually(noticed, func() string {
		var err error
		reason, err = fleetdtest.ConnackReason(net.JoinHostPort(brokerHost, "443"),
			&tls.Config{RootCAs: roots, ServerName: brokerHost, Certificates: []tls.Certificate{*left}}, httpTimeout, "e2e-"+randomHex(t, 4))
		if err != nil {
			return "the broker does not answer a client that trusts the new CA alone: " + err.Error()
		}
		return ""
	})
	if reason != 0x87 {
		t.Errorf("the device under the old CA is answered the CONNACK reason 0x%02X after the overlap, want 0x87, Not authorized", reason)
	}
	d.waitLogged(t, brokerName, `"reason":"untrusted"`, time.Minute)
	if now := d.pods(t, brokerPodSelector); len(now) != 1 || len(pods) != 1 || now[0].Metadata.Name != pods[0].Metadata.Name {
		t.Errorf("the broker runs the pods %v, want the one of before the CA was replaced, %v", names(now), names(pods))
	}

	// A device enrolled now is under the new CA and is admitted.
	did, key = d.approveNewDevice(t)
	enrolled, leaf := deviceOf(did, key)
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: roots, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		t.Errorf("the certificate of a device enrolled after the overlap does not verify under the new CA: %v", err)
	}
	eventually(readyWithin, func() string {
		code, err := fleetdtest.ConnackReason(net.JoinHostPort(brokerHost, "443"),
			&tls.Config{RootCAs: roots, ServerName: brokerHost, Certificates: []tls.Certificate{*enrolled}}, httpTimeout, "e2e-"+randomHex(t, 4))
		if err != nil || code != 0 {
			return fmt.Sprintf("the device under the new CA is answered the CONNACK reason 0x%02X (%v)", code, err)
		}
		return ""
	})

	// The fleet service has the route's Certificate issued anew and empties
	// the route, which the openshift-routes controller then fills from it:
	// the router presents a certificate under the new CA.
	eventually(readyWithin, func() string {
		conn, err := tls.DialWithDialer(&net.Dialer{Timeout: httpTimeout}, "tcp", net.JoinHostPort(d.Host, "443"),
			&tls.Config{RootCAs: roots, ServerName: d.Host})
		if err != nil {
			return fmt.Sprintf("after the overlap the route's certificate does not verify under the new CA: %v", err)
		}
		_ = conn.Close()
		return ""
	})
}

func TestWithoutCertManagerTheApplyFailsAndTheFleetServiceDoesNotStart(t *testing.T) {
	kubeconfig := os.Getenv(noCertManagerKubeconfigEnv)
	if kubeconfig == "" {
		t.Skipf("%s is not set: no cluster without cert-manager to apply to", noCertManagerKubeconfigEnv)
	}
	ns := os.Getenv(namespaceEnv)
	if ns == "" {
		out, stderr, exit := ocRun(t, kubeconfig, nil, "project", "-q")
		if exit != 0 {
			t.Fatalf("oc project -q on the cluster without cert-manager: exit %d: %s", exit, stderr)
		}
		ns = strings.TrimSpace(out)
	}
	values := map[string]string{
		namespaceEnv:       ns,
		imageEnv:           envOr(imageEnv, "ghcr.io/fleetd-e2e/fleetd:none"),
		bootstrapImageEnv:  envOr(bootstrapImageEnv, envOr(imageEnv, "ghcr.io/fleetd-e2e/fleetd:none")),
		routeHostEnv:       envOr(routeHostEnv, "fleetd.example.invalid"),
		brokerRouteHostEnv: envOr(brokerRouteHostEnv, "fleetd-broker.example.invalid"),
		adminEmailEnv:      envOr(adminEmailEnv, defaultAdminEmail),

		registryImageEnv:               envOr(registryImageEnv, defaultRegistryImage),
		registryRouteHostEnv:           envOr(registryRouteHostEnv, "fleetreg.example.invalid"),
		registryCredentialRouteHostEnv: envOr(registryCredentialRouteHostEnv, "fleetreg-credential.example.invalid"),
	}
	overlay := writeE2EOverlay(t, t.TempDir(), values)
	t.Cleanup(func() {
		ocRun(t, kubeconfig, nil, "delete", "-k", overlay, "--ignore-not-found", "--wait=true")
		ocRun(t, kubeconfig, nil, "delete", "secret", adminTokenSecret, "-n", ns, "--ignore-not-found")
	})

	stdout, stderr, exit := ocRun(t, kubeconfig, nil, "apply", "-k", overlay)
	if exit == 0 {
		t.Fatalf("oc apply -k on a cluster without cert-manager exit = 0, want non-zero; stdout: %s", stdout)
	}
	for _, kind := range []string{"Issuer", "Certificate"} {
		if !strings.Contains(stderr, `"`+kind+`"`) {
			t.Errorf("stderr does not name the kind %s: %s", kind, stderr)
		}
	}

	time.Sleep(60 * time.Second)
	out, stderr, exit := ocRun(t, kubeconfig, nil, "get", "pods", "-n", ns, "-l", serverPodSelector, "-o", "json")
	if exit != 0 {
		t.Fatalf("oc get pods: exit %d: %s", exit, stderr)
	}
	for _, p := range decodeObjects(t, out) {
		if conditionTrue(t, p, "Ready") {
			t.Errorf("pod %s of the fleet service is ready on a cluster without cert-manager", p.Metadata.Name)
		}
	}
}

// ---------------------------------------------------------------------------
// Assertions shared by the offline and the cluster checks.
// ---------------------------------------------------------------------------

// assertPublishedOnlyThroughAnEdgeRoute checks that the fleet service's port
// is reached only through a ClusterIP Service and one edge Route without an
// insecure policy that reads its certificate from no Secret, and that no
// other Service or Route publishes anything without TLS: the one other Route,
// the broker's, passes TLS through to the broker.
func assertPublishedOnlyThroughAnEdgeRoute(t *testing.T, objs []object) {
	t.Helper()
	d := named(t, objs, "Deployment", deploymentName)
	podLabels := spec[deploymentSpec](t, d).Template.Metadata.Labels

	var toFleetd []string
	for _, s := range ofKind(objs, "Service") {
		ss := spec[serviceSpec](t, s)
		if ss.Type != "" && ss.Type != "ClusterIP" {
			t.Errorf("Service %s is of type %s, want ClusterIP", s.Metadata.Name, ss.Type)
		}
		for _, p := range ss.Ports {
			if p.NodePort != 0 {
				t.Errorf("Service %s publishes node port %d", s.Metadata.Name, p.NodePort)
			}
		}
		if len(ss.ExternalIPs) > 0 {
			t.Errorf("Service %s has external IPs %v", s.Metadata.Name, ss.ExternalIPs)
		}
		if len(ss.Selector) > 0 && subset(ss.Selector, podLabels) {
			toFleetd = append(toFleetd, s.Metadata.Name)
		}
	}
	if len(toFleetd) != 1 {
		t.Fatalf("Services %v lead to the fleet service, want exactly one", toFleetd)
	}

	// Four Routes and no other: the fleet service's and the registry front's
	// end TLS at the router, the broker's and the front's credential
	// endpoint's pass it through.
	passthrough := map[string]string{brokerName: brokerName, registryCredentialName: registryName}
	seen := map[string]bool{}
	var routes []routeSpec
	for _, o := range ofKind(objs, "Route") {
		r := spec[routeSpec](t, o)
		seen[o.Metadata.Name] = true
		if r.To.Kind == "Service" && r.To.Name == toFleetd[0] {
			routes = append(routes, r)
			continue
		}
		if o.Metadata.Name == registryName && r.To.Kind == "Service" && r.To.Name == registryName {
			if r.TLS == nil || r.TLS.Termination != "edge" {
				t.Errorf("the Route %s's TLS is %+v, want edge termination", o.Metadata.Name, r.TLS)
			} else if p := r.TLS.InsecureEdgeTerminationPolicy; p != "" && p != "None" {
				t.Errorf("the Route %s's insecureEdgeTerminationPolicy is %q, want none", o.Metadata.Name, p)
			}
			continue
		}
		if service, ok := passthrough[o.Metadata.Name]; !ok || r.To.Kind != "Service" || r.To.Name != service {
			t.Errorf("the namespace holds the Route %s to %s %s, want only the fleet service's, the broker's and the registry front's two", o.Metadata.Name, r.To.Kind, r.To.Name)
		}
		if r.TLS == nil || r.TLS.Termination != "passthrough" {
			t.Errorf("the Route %s's TLS is %+v, want passthrough", o.Metadata.Name, r.TLS)
		} else if p := r.TLS.InsecureEdgeTerminationPolicy; p != "" && p != "None" {
			t.Errorf("the Route %s's insecureEdgeTerminationPolicy is %q, want none", o.Metadata.Name, p)
		}
	}
	for _, name := range []string{brokerName, registryName, registryCredentialName} {
		if !seen[name] {
			t.Errorf("the namespace holds no Route %s", name)
		}
	}
	if len(routes) != 1 {
		t.Fatalf("%d Routes lead to the fleet service, want 1", len(routes))
	}
	r := routes[0]
	if r.TLS == nil || r.TLS.Termination != "edge" {
		t.Fatalf("the Route's TLS is %+v, want edge termination", r.TLS)
	}
	if p := r.TLS.InsecureEdgeTerminationPolicy; p != "" && p != "None" {
		t.Errorf("the Route's insecureEdgeTerminationPolicy is %q, want none", p)
	}
	if r.TLS.ExternalCertificate != nil {
		t.Errorf("the Route reads its certificate from the Secret %q, which the first apply cannot count on", r.TLS.ExternalCertificate.Name)
	}
}

// assertMountsNoCAKey checks that the pod mounts only the certificate of the
// CA's Secret ca, never its key, and reads no key from a Secret into its
// environment. The key of another Secret may be mounted: the broker's and the
// fleet service's own, of their certificates under the CA.
func assertMountsNoCAKey(t *testing.T, pod podSpec, ca string) {
	t.Helper()
	for _, v := range pod.Volumes {
		var sources []secretProjection
		if v.Secret != nil {
			sources = append(sources, secretProjection{Name: v.Secret.SecretName, Items: v.Secret.Items})
		}
		if v.Projected != nil {
			for _, s := range v.Projected.Sources {
				if s.Secret != nil {
					sources = append(sources, *s.Secret)
				}
			}
		}
		for _, s := range sources {
			if s.Name == ca && len(s.Items) == 0 {
				t.Errorf("volume %s mounts every key of the CA's Secret %s, its key included", v.Name, ca)
			}
			for _, item := range s.Items {
				if item.Key == "tls.key" && s.Name == ca {
					t.Errorf("volume %s mounts tls.key of the CA's Secret %s", v.Name, s.Name)
				}
			}
		}
	}
	for _, c := range slices.Concat(pod.InitContainers, pod.Containers) {
		for _, e := range c.Env {
			if e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil && e.ValueFrom.SecretKeyRef.Key == "tls.key" {
				t.Errorf("container %s reads tls.key of the Secret %s into %s", c.Name, e.ValueFrom.SecretKeyRef.Name, e.Name)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// Rendering.
// ---------------------------------------------------------------------------

// renderLabel is the label the conversion to JSON removes, which no object
// carries: `label --local` is the one way oc and kubectl print objects as
// JSON without a cluster.
const renderLabel = "fleetd-render-check"

// kubeTool is oc, else kubectl, on PATH. The offline checks are skipped when
// neither is there.
func kubeTool(t *testing.T) string {
	t.Helper()
	for _, name := range []string{"oc", "kubectl"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	t.Skip("neither oc nor kubectl is on PATH: the manifests cannot be rendered")
	return ""
}

// forEachOverlay renders the example overlay and the e2e overlay filled with
// renderValues, and runs check on each in a subtest.
func forEachOverlay(t *testing.T, check func(t *testing.T, objs []object)) {
	t.Helper()
	kubeTool(t)
	t.Run("example", func(t *testing.T) {
		check(t, render(t, filepath.Join(testutil.RepoRoot(t), "deploy", "openshift", "overlays", "example")))
	})
	t.Run("e2e", func(t *testing.T) {
		check(t, render(t, writeE2EOverlay(t, t.TempDir(), renderValues)))
	})
}

// render builds the kustomization in dir and returns its objects, without a
// cluster.
func render(t *testing.T, dir string) []object {
	t.Helper()
	tool := kubeTool(t)
	env := append(os.Environ(), "KUBECONFIG="+os.DevNull)
	yaml, stderr, exit := testutil.Run(t, tool, env, nil, renderTimeout, "kustomize", dir)
	if exit != 0 {
		t.Fatalf("%s kustomize %s: exit %d: %s", filepath.Base(tool), dir, exit, stderr)
	}
	out, stderr, exit := testutil.Run(t, tool, env, strings.NewReader(yaml), renderTimeout,
		"label", "--local", "-f", "-", "-o", "json", renderLabel+"-")
	if exit != 0 {
		t.Fatalf("%s label --local: exit %d: %s", filepath.Base(tool), exit, stderr)
	}
	objs := decodeObjects(t, out)
	if len(objs) == 0 {
		t.Fatalf("%s renders no objects", dir)
	}
	return objs
}

// writeE2EOverlay copies deploy/openshift into dir, fills the placeholders of
// the e2e overlay with values, and returns the overlay's directory.
func writeE2EOverlay(t testing.TB, dir string, values map[string]string) string {
	t.Helper()
	overlay, err := expandE2EOverlay(testutil.RepoRoot(t), dir, values)
	if err != nil {
		t.Fatal(err)
	}
	return overlay
}

// expandE2EOverlay copies root's deploy/openshift into dir and replaces each
// ${NAME} of the copied e2e overlay with values[NAME]; a placeholder without a
// value is an error that names it.
func expandE2EOverlay(root, dir string, values map[string]string) (string, error) {
	dst := filepath.Join(dir, "openshift")
	if err := os.CopyFS(dst, os.DirFS(filepath.Join(root, "deploy", "openshift"))); err != nil {
		return "", fmt.Errorf("copying the manifests: %w", err)
	}
	overlay := filepath.Join(dst, "overlays", "e2e")
	path := filepath.Join(overlay, "kustomization.yaml")
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("reading the e2e overlay: %w", err)
	}
	var missing []string
	expanded := os.Expand(string(raw), func(name string) string {
		v := values[name]
		if v == "" && !slices.Contains(missing, name) {
			missing = append(missing, name)
		}
		return v
	})
	if len(missing) > 0 {
		return "", fmt.Errorf("the e2e overlay needs %s", strings.Join(missing, ", "))
	}
	if err := os.WriteFile(path, []byte(expanded), 0o600); err != nil {
		return "", fmt.Errorf("writing the e2e overlay: %w", err)
	}
	return overlay, nil
}

// ---------------------------------------------------------------------------
// The deployment on a cluster.
// ---------------------------------------------------------------------------

// deployment is the fleet service applied to FLEETD_E2E_NAMESPACE with the
// e2e overlay, as the cluster checks share it.
type deployment struct {
	// Values filled the e2e overlay at the last apply.
	Values map[string]string
	// Namespace and Host are where it runs and the route's host.
	Namespace, Host string
	// dir holds the expanded overlays, the CA file and fleetctl's home.
	dir string
	// overlay is the directory of the last expanded e2e overlay.
	overlay string
	// AppliedAt is when the first apply started, and ReadyAfter how long it
	// took until /readyz answered 200 at the route's host over HTTPS.
	AppliedAt  time.Time
	ReadyAfter time.Duration
	// AdminToken is the token of the Secret fleetd-admin-token.
	AdminToken string
	// CAPEM is the ca.crt of the CA's Secret, and CAFile a
	// file that holds it.
	CAPEM  []byte
	CAFile string
	// Fleetctl is the fleetctl binary, and home its HOME.
	Fleetctl string
	home     string
}

// shared is the one deployment the cluster checks share, made by the first
// check that needs it and deleted by TestMain after the last.
var shared struct {
	once sync.Once
	d    *deployment
	err  error
}

func TestMain(m *testing.M) {
	code := m.Run()
	if d := shared.d; d != nil {
		if err := d.teardown(); err != nil {
			fmt.Fprintf(os.Stderr, "deleting the fleet service from %s: %v\n", d.Namespace, err)
			if code == 0 {
				code = 1
			}
		}
	}
	os.Exit(code)
}

// onCluster returns the shared deployment, applying it on the first call. A
// check is skipped when FLEETD_E2E_NAMESPACE is not set.
func onCluster(t *testing.T) *deployment {
	t.Helper()
	if os.Getenv(namespaceEnv) == "" {
		t.Skipf("%s is not set: no cluster to apply the manifests to", namespaceEnv)
	}
	shared.once.Do(func() {
		shared.err = errors.New("the first apply did not finish; see the first check's failure")
		shared.d = &deployment{}
		shared.d.deploy(t)
		shared.err = nil
	})
	if shared.err != nil {
		t.Fatalf("deploying the fleet service: %v", shared.err)
	}
	return shared.d
}

// deploy applies the e2e overlay to the empty namespace FLEETD_E2E_NAMESPACE,
// waits until the fleet service answers /readyz at the route's host, and reads
// the admin token and the CA certificate from their Secrets.
func (d *deployment) deploy(t *testing.T) {
	t.Helper()
	d.Namespace = os.Getenv(namespaceEnv)
	dir, err := os.MkdirTemp("", "fleetd-e2e-")
	if err != nil {
		t.Fatal(err)
	}
	d.dir = dir
	d.home = filepath.Join(dir, "home")
	if err := os.Mkdir(d.home, 0o700); err != nil {
		t.Fatal(err)
	}
	d.Values = clusterValues(t, d.Namespace)
	d.Host = d.Values[routeHostEnv]

	if left := d.oc(t, "get", "deployment/"+deploymentName, "job/"+jobName, "secret/"+adminTokenSecret,
		"secret/"+caSecret, "secret/"+registryUpstreamSecret, "secret/"+registrySigningKeySecret,
		"--ignore-not-found", "-o", "name"); strings.TrimSpace(left) != "" {
		t.Fatalf("the namespace %s is not empty: %s", d.Namespace, left)
	}
	if d.Fleetctl = os.Getenv(fleetctlEnv); d.Fleetctl == "" {
		if d.Fleetctl, err = testutil.Build(dir, "fleetctl", testutil.FleetctlPackage, testutil.FleetctlLDFlags); err != nil {
			t.Fatal(err)
		}
	}

	// The front starts only with its two Secrets, which no manifest holds.
	d.createRegistrySecrets(t)
	d.AppliedAt = time.Now()
	d.apply(t, d.Values)
	d.ReadyAfter = d.waitReady(t, d.AppliedAt, firstStartLimit)
	t.Logf("the fleet service answered /readyz at %s %s after the apply", d.Host, d.ReadyAfter.Round(time.Second))
	d.AdminToken = d.secretAdminToken(t)
}

// clusterValues are the e2e overlay's values from the environment, with their
// defaults; the route's host is fleetd-<namespace> under the cluster's apps
// domain unless FLEETD_E2E_ROUTE_HOST is set, and the host of the broker's
// route fleetd-broker-<namespace> unless FLEETD_E2E_BROKER_ROUTE_HOST is. The
// hosts of the registry front's two routes are fleetreg-<namespace> and
// fleetreg-credential-<namespace> there, unless FLEETD_E2E_REGISTRY_ROUTE_HOST
// and FLEETD_E2E_REGISTRY_CREDENTIAL_ROUTE_HOST are set.
func clusterValues(t *testing.T, namespace string) map[string]string {
	t.Helper()
	image := os.Getenv(imageEnv)
	if image == "" {
		t.Fatalf("%s is not set: name the fleet service's image, such as ghcr.io/rhadp/fleetd:<version>", imageEnv)
	}
	host, brokerHost := os.Getenv(routeHostEnv), os.Getenv(brokerRouteHostEnv)
	registryHost, credentialHost := os.Getenv(registryRouteHostEnv), os.Getenv(registryCredentialRouteHostEnv)
	if host == "" || brokerHost == "" || registryHost == "" || credentialHost == "" {
		out, stderr, exit := ocRun(t, "", nil, "get", "ingresses.config.openshift.io", "cluster", "-o", "jsonpath={.spec.domain}")
		if exit != 0 || strings.TrimSpace(out) == "" {
			t.Fatalf("%s, %s, %s or %s is not set and the cluster's apps domain cannot be read: exit %d: %s",
				routeHostEnv, brokerRouteHostEnv, registryRouteHostEnv, registryCredentialRouteHostEnv, exit, stderr)
		}
		if host == "" {
			host = "fleetd-" + namespace + "." + strings.TrimSpace(out)
		}
		if brokerHost == "" {
			brokerHost = "fleetd-broker-" + namespace + "." + strings.TrimSpace(out)
		}
		if registryHost == "" {
			registryHost = "fleetreg-" + namespace + "." + strings.TrimSpace(out)
		}
		if credentialHost == "" {
			credentialHost = "fleetreg-credential-" + namespace + "." + strings.TrimSpace(out)
		}
	}
	return map[string]string{
		namespaceEnv:       namespace,
		imageEnv:           image,
		bootstrapImageEnv:  envOr(bootstrapImageEnv, image),
		routeHostEnv:       host,
		brokerRouteHostEnv: brokerHost,
		adminEmailEnv:      envOr(adminEmailEnv, defaultAdminEmail),

		registryImageEnv:               envOr(registryImageEnv, defaultRegistryImage),
		registryRouteHostEnv:           registryHost,
		registryCredentialRouteHostEnv: credentialHost,
	}
}

// createRegistrySecrets creates the two Secrets of the registry front that
// are the operator's to create: the upstream credentials, none here, and a
// signing key of 32 random bytes.
func (d *deployment) createRegistrySecrets(t *testing.T) {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	upstream, signingKey := filepath.Join(d.dir, "credentials.json"), filepath.Join(d.dir, "signing.key")
	for file, content := range map[string][]byte{upstream: []byte(`{"registries": {}}`), signingKey: key} {
		if err := os.WriteFile(file, content, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	d.oc(t, "create", "secret", "generic", registryUpstreamSecret, "--from-file=credentials.json="+upstream)
	d.oc(t, "create", "secret", "generic", registrySigningKeySecret, "--from-file=key="+signingKey)
}

// apply fills the e2e overlay with values, runs `oc apply -k` on it and
// returns what oc printed.
func (d *deployment) apply(t *testing.T, values map[string]string) string {
	t.Helper()
	dir, err := os.MkdirTemp(d.dir, "overlay-")
	if err != nil {
		t.Fatal(err)
	}
	d.overlay = writeE2EOverlay(t, dir, values)
	stdout, stderr, exit := ocRun(t, "", nil, "apply", "-k", d.overlay)
	if exit != 0 {
		t.Fatalf("oc apply -k: exit %d; stdout %s; stderr %s", exit, stdout, stderr)
	}
	return stdout
}

// waitReady waits until the Deployment has rolled out and /readyz answers 200
// at the route's host over HTTPS, trusting only the CA, at most limit after
// since; it returns how long after since that was.
func (d *deployment) waitReady(t *testing.T, since time.Time, limit time.Duration) time.Duration {
	t.Helper()
	deadline := since.Add(limit)
	remaining := func() string { return max(time.Until(deadline), time.Second).Round(time.Second).String() }
	if _, stderr, exit := ocRun(t, "", nil, "rollout", "status", "deployment/"+deploymentName, "-n", d.Namespace, "--timeout="+remaining()); exit != 0 {
		t.Fatalf("the Deployment %s did not roll out within %s: %s", deploymentName, limit, stderr)
	}
	for d.CAPEM == nil {
		out, _, exit := ocRun(t, "", nil, "get", "secret", caSecret, "-n", d.Namespace, "--ignore-not-found", "-o", "jsonpath={.data.ca\\.crt}")
		if exit == 0 && strings.TrimSpace(out) != "" {
			d.CAPEM = d.secretData(t, caSecret, "ca.crt")
			d.CAFile = filepath.Join(d.dir, "ca.pem")
			if err := os.WriteFile(d.CAFile, d.CAPEM, 0o600); err != nil {
				t.Fatal(err)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the Secret %s holds no ca.crt within %s", caSecret, limit)
		}
		time.Sleep(2 * time.Second)
	}
	for {
		status, err := d.tryHTTPS("/readyz")
		if err == nil && status == http.StatusOK {
			return time.Since(since)
		}
		if time.Now().After(deadline) {
			t.Fatalf("GET https://%s/readyz did not answer 200 within %s: %d %v", d.Host, limit, status, err)
		}
		time.Sleep(2 * time.Second)
	}
}

// teardown deletes what the checks applied, the Secrets the Job and
// cert-manager made, and the expanded overlays.
func (d *deployment) teardown() error {
	defer os.RemoveAll(d.dir)
	if d.overlay == "" {
		// Nothing was applied: what the namespace holds is not the checks'.
		return nil
	}
	var errs []error
	run := func(args ...string) {
		cmd := exec.Command("oc", args...)
		if out, err := cmd.CombinedOutput(); err != nil {
			errs = append(errs, fmt.Errorf("oc %s: %w: %s", strings.Join(args, " "), err, out))
		}
	}
	run("delete", "-k", d.overlay, "--ignore-not-found", "--wait=true", "--timeout=5m")
	run("delete", "secret", adminTokenSecret, caSecret, serverSecret, brokerServerSecret, brokerClientSecret,
		registryUpstreamSecret, registrySigningKeySecret, registryServerSecret, registryClientSecret, "-n", d.Namespace, "--ignore-not-found")
	run("delete", "certificaterequests.cert-manager.io", "--all", "-n", d.Namespace, "--ignore-not-found")
	return errors.Join(errs...)
}

// oc runs oc with args in the deployment's namespace and returns its stdout;
// a non-zero exit fails the test.
func (d *deployment) oc(t *testing.T, args ...string) string {
	t.Helper()
	args = append(args, "-n", d.Namespace)
	stdout, stderr, exit := ocRun(t, "", nil, args...)
	if exit != 0 {
		t.Fatalf("oc %s: exit %d: %s", strings.Join(args, " "), exit, stderr)
	}
	return stdout
}

// get returns one object of the namespace.
func (d *deployment) get(t *testing.T, resource, name string) object {
	t.Helper()
	objs := decodeObjects(t, d.oc(t, "get", resource, name, "-o", "json"))
	if len(objs) != 1 {
		t.Fatalf("oc get %s %s returned %d objects", resource, name, len(objs))
	}
	return objs[0]
}

// list returns the objects of the given resources in the namespace.
func (d *deployment) list(t *testing.T, resources string) []object {
	t.Helper()
	return decodeObjects(t, d.oc(t, "get", resources, "-o", "json"))
}

// pods returns the pods of the namespace that match selector, by name.
func (d *deployment) pods(t *testing.T, selector string) []object {
	t.Helper()
	pods := decodeObjects(t, d.oc(t, "get", "pods", "-l", selector, "-o", "json"))
	slices.SortFunc(pods, func(a, b object) int { return strings.Compare(a.Metadata.Name, b.Metadata.Name) })
	return pods
}

// secretData returns one key of a Secret of the namespace, decoded.
func (d *deployment) secretData(t *testing.T, name, key string) []byte {
	t.Helper()
	var secret struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal([]byte(d.oc(t, "get", "secret", name, "-o", "json")), &secret); err != nil {
		t.Fatalf("decoding the Secret %s: %v", name, err)
	}
	encoded, ok := secret.Data[key]
	if !ok {
		t.Fatalf("the Secret %s has no key %s", name, key)
	}
	value, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("decoding %s of the Secret %s: %v", key, name, err)
	}
	return value
}

// secretAdminToken returns the admin token of the Secret fleetd-admin-token.
func (d *deployment) secretAdminToken(t *testing.T) string {
	t.Helper()
	return string(d.secretData(t, adminTokenSecret, adminTokenKey))
}

// runningImageDigest returns the image the fleet service's pod runs, by
// digest: another reference to the image, for an apply with another image.
func (d *deployment) runningImageDigest(t *testing.T) string {
	t.Helper()
	pods := d.pods(t, serverPodSelector)
	if len(pods) != 1 {
		t.Fatalf("the fleet service runs %d pods, want 1", len(pods))
	}
	var status struct {
		ContainerStatuses []struct {
			Name    string `json:"name"`
			ImageID string `json:"imageID"`
		} `json:"containerStatuses"`
	}
	if err := json.Unmarshal(pods[0].Status, &status); err != nil {
		t.Fatalf("decoding the pod's status: %v", err)
	}
	for _, c := range status.ContainerStatuses {
		if c.Name == "fleetd" && strings.Contains(c.ImageID, "@sha256:") {
			return strings.TrimPrefix(c.ImageID, "docker-pullable://")
		}
	}
	t.Fatalf("the fleet service's pod reports no image digest: %s", pods[0].Status)
	return ""
}

// httpsAnswer is a status and a body.
type httpsAnswer struct {
	status int
	body   []byte
}

// client is an HTTPS client that trusts only the CA of the deployment.
func (d *deployment) client(caPEM []byte) (*http.Client, error) {
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("the CA holds no certificate")
	}
	return &http.Client{
		Timeout:   httpTimeout,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: d.Host}},
	}, nil
}

// tryHTTPS sends GET path to the route's host over HTTPS and returns the
// status.
func (d *deployment) tryHTTPS(path string) (int, error) {
	c, err := d.client(d.CAPEM)
	if err != nil {
		return 0, err
	}
	resp, err := c.Get("https://" + d.Host + path)
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	return resp.StatusCode, nil
}

// https sends a request without a body to the route's host over HTTPS.
func (d *deployment) https(t *testing.T, method, path string) httpsAnswer {
	t.Helper()
	c, err := d.client(d.CAPEM)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(method, "https://"+d.Host+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("%s https://%s%s: %v", method, d.Host, path, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return httpsAnswer{status: resp.StatusCode, body: body}
}

// httpsJSON sends a request to the route's host over HTTPS, trusting only the
// deployment's CA, with body as JSON (none when nil) and headers, and no
// operator credential, as a device sends it.
func (d *deployment) httpsJSON(t *testing.T, method, path string, body any, headers map[string]string) httpsAnswer {
	t.Helper()
	c, err := d.client(d.CAPEM)
	if err != nil {
		t.Fatal(err)
	}
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, "https://"+d.Host+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("%s https://%s%s: %v", method, d.Host, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return httpsAnswer{status: resp.StatusCode, body: raw}
}

// requestEnrollment sends, as a device does, the enrollment request of did as
// a device of deviceType with token and the signing request of a new P-256
// key, which it returns; an answer other than 202 fails the test.
func (d *deployment) requestEnrollment(t *testing.T, token, did, deviceType string) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	csr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: did}}, key)
	if err != nil {
		t.Fatal(err)
	}
	if a := d.httpsJSON(t, http.MethodPost, "/enroll/requests", map[string]string{
		"token":        token,
		"did":          did,
		"device_type":  deviceType,
		"architecture": "aarch64",
		"csr":          string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csr})),
	}, nil); a.status != http.StatusAccepted {
		t.Fatalf("the device's enrollment request: status %d, want 202: %s", a.status, a.body)
	}
	return key
}

// enrollmentOutcome asks, as a device does, for the outcome of did's
// enrollment request, signed with key, and returns its state, certificate
// and broker address; an answer other than 200 fails the test.
func (d *deployment) enrollmentOutcome(t *testing.T, key *ecdsa.PrivateKey, did string) (state, certificate, brokerURL string) {
	t.Helper()
	stamp := time.Now().UTC().Format(time.RFC3339)
	digest := sha256.Sum256([]byte("GET /enroll/requests/" + did + "\n" + stamp))
	sig, err := ecdsa.SignASN1(rand.Reader, key, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	a := d.httpsJSON(t, http.MethodGet, "/enroll/requests/"+did, nil, map[string]string{
		"X-Fleet-Timestamp": stamp,
		"X-Fleet-Signature": base64.StdEncoding.EncodeToString(sig),
	})
	var outcome struct {
		State       string `json:"state"`
		Certificate string `json:"certificate"`
		BrokerURL   string `json:"broker_url"`
	}
	if err := json.Unmarshal(a.body, &outcome); a.status != http.StatusOK || err != nil {
		t.Fatalf("the device's outcome: status %d, want 200: %s", a.status, a.body)
	}
	return outcome.State, outcome.Certificate, outcome.BrokerURL
}

// approveNewDevice does what an operator and a device do until the device is
// approved: a device type, an enrollment token, the device's request with a
// new key, and the approval. It returns the device's DID and key.
func (d *deployment) approveNewDevice(t *testing.T) (did string, key *ecdsa.PrivateKey) {
	t.Helper()
	did, key, _ = d.approveNewDeviceOfType(t)
	return did, key
}

// approveNewDeviceOfType is approveNewDevice, which also returns the name of
// the device type it created.
func (d *deployment) approveNewDeviceOfType(t *testing.T) (did string, key *ecdsa.PrivateKey, deviceType string) {
	t.Helper()
	deviceType = "e2e-" + randomHex(t, 4)
	typeFile := filepath.Join(t.TempDir(), "device-type.json")
	if err := os.WriteFile(typeFile, []byte(`{"name": "`+deviceType+`", "os_image_repository": "ghcr.io/fleetd-e2e/os", "architecture": "aarch64"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	d.mustFleetctl(t, d.AdminToken, "device-type", "create", typeFile)
	var issued struct {
		Items []struct {
			Token string `json:"token"`
		} `json:"items"`
	}
	testutil.DecodeOneJSON(t, d.mustFleetctl(t, d.AdminToken, "enrollment", "token", "create"), &issued)
	if len(issued.Items) != 1 || issued.Items[0].Token == "" {
		t.Fatalf("fleetctl enrollment token create issued %d tokens, want 1", len(issued.Items))
	}
	did = randomHex(t, 16)
	key = d.requestEnrollment(t, issued.Items[0].Token, did, deviceType)
	d.mustFleetctl(t, d.AdminToken, "enrollment", "approve", did)
	return did, key, deviceType
}

// connectToBroker connects to the broker at the host of its route, on the
// router's port, as an MQTT 5 client that trusts only the deployment's CA
// and presents certificate, when it is not nil. It returns the reason code
// of the CONNACK, or the error when there was none.
func (d *deployment) connectToBroker(t *testing.T, host string, certificate *tls.Certificate) (byte, error) {
	t.Helper()
	cfg := &tls.Config{RootCAs: pool(t, d.CAPEM), ServerName: host}
	if certificate != nil {
		cfg.Certificates = []tls.Certificate{*certificate}
	}
	return fleetdtest.ConnackReason(net.JoinHostPort(host, "443"), cfg, httpTimeout, "e2e-"+randomHex(t, 4))
}

// waitLogged waits until the log of the Deployment name holds text, at most
// for limit, and fails the test when it does not.
func (d *deployment) waitLogged(t *testing.T, name, text string, limit time.Duration) {
	t.Helper()
	var logs string
	for deadline := time.Now().Add(limit); ; time.Sleep(2 * time.Second) {
		logs = d.oc(t, "logs", "deployment/"+name, "--tail=-1")
		if strings.Contains(logs, text) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the log of the Deployment %s does not hold %s within %s:\n%s", name, text, limit, logs)
		}
	}
}

// keysOf returns the keys of m, sorted.
func keysOf(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// fleetctlWithCA runs fleetctl with args against the route's host, with token
// and the CA file caFile, and returns its stdout, stderr and exit code.
func (d *deployment) fleetctlWithCA(t *testing.T, caFile, token string, args ...string) (string, string, int) {
	t.Helper()
	args = append(args, "--endpoint-url", "https://"+d.Host, "--api-key", token, "--ca-file", caFile)
	return testutil.Run(t, d.Fleetctl, testutil.FleetctlEnv(d.home), nil, fleetctlTimeout, args...)
}

// mustFleetctl runs fleetctl with the deployment's CA file and returns its
// stdout; a non-zero exit fails the test.
func (d *deployment) mustFleetctl(t *testing.T, token string, args ...string) string {
	t.Helper()
	stdout, stderr, exit := d.fleetctlWithCA(t, d.CAFile, token, args...)
	if exit != 0 {
		t.Fatalf("fleetctl %s: exit %d; stdout %s; stderr %s", strings.Join(args, " "), exit, stdout, stderr)
	}
	return stdout
}

// agent is a local user with a personal access token that may read the audit
// log.
type agent struct {
	Username, ID, Token string
}

// createAgent creates a local user and a token for it with the admin token.
func (d *deployment) createAgent(t *testing.T) agent {
	t.Helper()
	a := agent{Username: "e2e-agent-" + randomHex(t, 4)}
	var user struct {
		ID string `json:"id"`
	}
	testutil.DecodeOneJSON(t, d.mustFleetctl(t, d.AdminToken, "admin", "users", "create",
		"--username", a.Username, "--email", a.Username+"@example.invalid"), &user)
	var token struct {
		Token string `json:"token"`
	}
	testutil.DecodeOneJSON(t, d.mustFleetctl(t, d.AdminToken, "admin", "tokens", "create", a.Username,
		"--name", "e2e", "--permissions", "audit:read"), &token)
	if user.ID == "" || token.Token == "" {
		t.Fatalf("creating %s gave user id %q and a token of %d bytes", a.Username, user.ID, len(token.Token))
	}
	a.ID, a.Token = user.ID, token.Token
	return a
}

// auditIDs returns the ids of the audit log's newest entries.
func (d *deployment) auditIDs(t *testing.T) []int64 {
	t.Helper()
	var page struct {
		Items []struct {
			ID int64 `json:"id"`
		} `json:"items"`
	}
	testutil.DecodeOneJSON(t, d.mustFleetctl(t, d.AdminToken, "audit", "list", "--limit", "1000"), &page)
	ids := make([]int64, 0, len(page.Items))
	for _, e := range page.Items {
		ids = append(ids, e.ID)
	}
	return ids
}

// assertAgentKept checks, with the admin token read from its Secret again,
// that the agent is still listed, its token still accepted, and every audit
// entry of audit still there.
func (d *deployment) assertAgentKept(t *testing.T, a agent, audit []int64) {
	t.Helper()
	admin := d.secretAdminToken(t)
	if users := d.mustFleetctl(t, admin, "admin", "users", "list"); !strings.Contains(users, `"`+a.Username+`"`) {
		t.Errorf("admin users list does not list %s: %s", a.Username, users)
	}
	if stdout, stderr, exit := d.fleetctlWithCA(t, d.CAFile, a.Token, "audit", "list", "--limit", "1"); exit != 0 {
		t.Errorf("the token of %s is no longer accepted: exit %d; stdout %s; stderr %s", a.Username, exit, stdout, stderr)
	}
	now := d.auditIDs(t)
	for _, id := range audit {
		if !slices.Contains(now, id) {
			t.Errorf("audit entry %d is gone", id)
		}
	}
}

// jobRun is what a Job's status says of its runs: when it completed, and how
// many pods succeeded and failed.
func jobRun(t *testing.T, job object) string {
	t.Helper()
	var status struct {
		CompletionTime string `json:"completionTime"`
		Succeeded      int    `json:"succeeded"`
		Failed         int    `json:"failed"`
	}
	if err := json.Unmarshal(job.Status, &status); err != nil {
		t.Fatalf("decoding the Job's status: %v", err)
	}
	return fmt.Sprintf("completed %s, %d succeeded, %d failed", status.CompletionTime, status.Succeeded, status.Failed)
}

// applyLines returns the lines of oc apply's output.
func applyLines(out string) []string {
	var lines []string
	for _, line := range strings.Split(out, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

// ocRun runs oc with args, with KUBECONFIG set to kubeconfig when it is not
// empty, and returns its stdout, stderr and exit code.
func ocRun(t testing.TB, kubeconfig string, stdin io.Reader, args ...string) (string, string, int) {
	t.Helper()
	bin, err := exec.LookPath("oc")
	if err != nil {
		t.Fatalf("oc is not on PATH: %v", err)
	}
	env := os.Environ()
	if kubeconfig != "" {
		env = append(env, "KUBECONFIG="+kubeconfig)
	}
	return testutil.Run(t, bin, env, stdin, ocTimeout, args...)
}

// ---------------------------------------------------------------------------
// The objects.
// ---------------------------------------------------------------------------

// object is a Kubernetes object, with the fields of the kinds the checks read.
type object struct {
	APIVersion string            `json:"apiVersion"`
	Kind       string            `json:"kind"`
	Metadata   objectMeta        `json:"metadata"`
	Spec       json.RawMessage   `json:"spec"`
	Status     json.RawMessage   `json:"status"`
	Data       map[string]string `json:"data"`
	Rules      []policyRule      `json:"rules"`
	RoleRef    struct {
		Kind string `json:"kind"`
		Name string `json:"name"`
	} `json:"roleRef"`
	Subjects []struct {
		Kind      string `json:"kind"`
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
	} `json:"subjects"`
	Items []json.RawMessage `json:"items"`

	// raw is the object as it was decoded.
	raw []byte
}

type objectMeta struct {
	Name            string            `json:"name"`
	Namespace       string            `json:"namespace"`
	UID             string            `json:"uid"`
	ResourceVersion string            `json:"resourceVersion"`
	Labels          map[string]string `json:"labels"`
	Annotations     map[string]string `json:"annotations"`
}

type policyRule struct {
	APIGroups     []string `json:"apiGroups"`
	Resources     []string `json:"resources"`
	ResourceNames []string `json:"resourceNames,omitempty"`
	Verbs         []string `json:"verbs"`
}

type labelSelector struct {
	MatchLabels map[string]string `json:"matchLabels"`
}

type deploymentSpec struct {
	Replicas *int          `json:"replicas"`
	Selector labelSelector `json:"selector"`
	Strategy struct {
		Type string `json:"type"`
	} `json:"strategy"`
	Template podTemplate `json:"template"`
}

type jobSpec struct {
	BackoffLimit            *int        `json:"backoffLimit"`
	TTLSecondsAfterFinished *int        `json:"ttlSecondsAfterFinished"`
	Template                podTemplate `json:"template"`
}

type podTemplate struct {
	Metadata objectMeta `json:"metadata"`
	Spec     podSpec    `json:"spec"`
}

type podSpec struct {
	ServiceAccountName string      `json:"serviceAccountName"`
	RestartPolicy      string      `json:"restartPolicy"`
	EnableServiceLinks *bool       `json:"enableServiceLinks"`
	HostNetwork        bool        `json:"hostNetwork"`
	HostPID            bool        `json:"hostPID"`
	HostIPC            bool        `json:"hostIPC"`
	InitContainers     []container `json:"initContainers"`
	Containers         []container `json:"containers"`
	Volumes            []volume    `json:"volumes"`
	SecurityContext    struct {
		RunAsNonRoot       *bool          `json:"runAsNonRoot"`
		RunAsUser          *int64         `json:"runAsUser"`
		RunAsGroup         *int64         `json:"runAsGroup"`
		FSGroup            *int64         `json:"fsGroup"`
		SupplementalGroups []int64        `json:"supplementalGroups"`
		SeccompProfile     *seccompConfig `json:"seccompProfile"`
	} `json:"securityContext"`
	Affinity *struct {
		PodAffinity *struct {
			Required []struct {
				LabelSelector labelSelector `json:"labelSelector"`
				TopologyKey   string        `json:"topologyKey"`
			} `json:"requiredDuringSchedulingIgnoredDuringExecution"`
		} `json:"podAffinity"`
	} `json:"affinity"`
}

type seccompConfig struct {
	Type string `json:"type"`
}

type container struct {
	Name    string   `json:"name"`
	Image   string   `json:"image"`
	Command []string `json:"command"`
	Args    []string `json:"args"`
	Env     []struct {
		Name      string        `json:"name"`
		Value     string        `json:"value"`
		ValueFrom *envVarSource `json:"valueFrom"`
	} `json:"env"`
	Ports []struct {
		Name          string `json:"name"`
		ContainerPort int    `json:"containerPort"`
		HostPort      int    `json:"hostPort"`
	} `json:"ports"`
	VolumeMounts    []volumeMount `json:"volumeMounts"`
	SecurityContext *struct {
		AllowPrivilegeEscalation *bool  `json:"allowPrivilegeEscalation"`
		Privileged               *bool  `json:"privileged"`
		ReadOnlyRootFilesystem   *bool  `json:"readOnlyRootFilesystem"`
		RunAsUser                *int64 `json:"runAsUser"`
		RunAsGroup               *int64 `json:"runAsGroup"`
		Capabilities             *struct {
			Add  []string `json:"add"`
			Drop []string `json:"drop"`
		} `json:"capabilities"`
	} `json:"securityContext"`
	Resources struct {
		Requests map[string]string `json:"requests"`
		Limits   map[string]string `json:"limits"`
	} `json:"resources"`
	ReadinessProbe *probe `json:"readinessProbe"`
	LivenessProbe  *probe `json:"livenessProbe"`
}

type envVarSource struct {
	ConfigMapKeyRef *keyRef `json:"configMapKeyRef"`
	SecretKeyRef    *keyRef `json:"secretKeyRef"`
}

type keyRef struct {
	Name string `json:"name"`
	Key  string `json:"key"`
}

type volumeMount struct {
	Name      string `json:"name"`
	MountPath string `json:"mountPath"`
	SubPath   string `json:"subPath"`
	ReadOnly  bool   `json:"readOnly"`
}

type probe struct {
	HTTPGet *struct {
		Path string          `json:"path"`
		Port json.RawMessage `json:"port"`
	} `json:"httpGet"`
}

type secretProjection struct {
	Name  string `json:"name"`
	Items []struct {
		Key  string `json:"key"`
		Path string `json:"path"`
	} `json:"items"`
}

type volume struct {
	Name                  string `json:"name"`
	PersistentVolumeClaim *struct {
		ClaimName string `json:"claimName"`
	} `json:"persistentVolumeClaim"`
	Secret *struct {
		SecretName string `json:"secretName"`
		Optional   *bool  `json:"optional"`
		Items      []struct {
			Key  string `json:"key"`
			Path string `json:"path"`
		} `json:"items"`
	} `json:"secret"`
	Projected *struct {
		Sources []struct {
			Secret *secretProjection `json:"secret"`
		} `json:"sources"`
	} `json:"projected"`
	HostPath json.RawMessage `json:"hostPath"`
}

type serviceSpec struct {
	Type        string            `json:"type"`
	Selector    map[string]string `json:"selector"`
	ExternalIPs []string          `json:"externalIPs"`
	Ports       []struct {
		NodePort int `json:"nodePort"`
	} `json:"ports"`
}

type routeSpec struct {
	Host string `json:"host"`
	To   struct {
		Kind string `json:"kind"`
		Name string `json:"name"`
	} `json:"to"`
	TLS *struct {
		Termination                   string `json:"termination"`
		InsecureEdgeTerminationPolicy string `json:"insecureEdgeTerminationPolicy"`
		Certificate                   string `json:"certificate"`
		Key                           string `json:"key"`
		ExternalCertificate           *struct {
			Name string `json:"name"`
		} `json:"externalCertificate"`
	} `json:"tls"`
}

type certificateSpec struct {
	IsCA        bool     `json:"isCA"`
	CommonName  string   `json:"commonName"`
	Duration    string   `json:"duration"`
	RenewBefore string   `json:"renewBefore"`
	SecretName  string   `json:"secretName"`
	DNSNames    []string `json:"dnsNames"`
	PrivateKey  *struct {
		Algorithm string `json:"algorithm"`
		Size      int    `json:"size"`
	} `json:"privateKey"`
	IssuerRef struct {
		Name  string `json:"name"`
		Kind  string `json:"kind"`
		Group string `json:"group"`
	} `json:"issuerRef"`
}

type issuerSpec struct {
	SelfSigned *struct{} `json:"selfSigned"`
	CA         *struct {
		SecretName string `json:"secretName"`
	} `json:"ca"`
}

type pvcSpec struct {
	AccessModes []string `json:"accessModes"`
}

// decodeObjects decodes a stream of JSON objects, expanding a List into its
// items.
func decodeObjects(t *testing.T, s string) []object {
	t.Helper()
	var objs []object
	dec := json.NewDecoder(strings.NewReader(s))
	for {
		var raw json.RawMessage
		if err := dec.Decode(&raw); err == io.EOF {
			return objs
		} else if err != nil {
			t.Fatalf("decoding objects: %v\n%s", err, s)
		}
		var o object
		if err := json.Unmarshal(raw, &o); err != nil {
			t.Fatalf("decoding an object: %v\n%s", err, raw)
		}
		if o.Kind == "List" || strings.HasSuffix(o.Kind, "List") {
			for _, item := range o.Items {
				objs = append(objs, decodeObjects(t, string(item))...)
			}
			continue
		}
		o.raw = raw
		objs = append(objs, o)
	}
}

// spec decodes the object's spec as T.
func spec[T any](t *testing.T, o object) T {
	t.Helper()
	var s T
	if err := json.Unmarshal(o.Spec, &s); err != nil {
		t.Fatalf("decoding the spec of %s/%s: %v", o.Kind, o.Metadata.Name, err)
	}
	return s
}

// ofKind returns the objects of one kind.
func ofKind(objs []object, kind string) []object {
	var out []object
	for _, o := range objs {
		if o.Kind == kind {
			out = append(out, o)
		}
	}
	return out
}

// one returns the one object of a kind, and fails the test when there is not
// exactly one.
func one(t *testing.T, objs []object, kind string) object {
	t.Helper()
	of := ofKind(objs, kind)
	if len(of) != 1 {
		t.Fatalf("the manifests hold %d objects of kind %s, want 1", len(of), kind)
	}
	return of[0]
}

// named returns the object of a kind and name, and fails the test when
// objs does not hold it.
func named(t *testing.T, objs []object, kind, name string) object {
	t.Helper()
	o := find(objs, kind, name)
	if o == nil {
		t.Fatalf("the manifests hold no %s %s", kind, name)
	}
	return *o
}

// find returns the object of a kind and name, or nil.
func find(objs []object, kind, name string) *object {
	for i := range objs {
		if objs[i].Kind == kind && objs[i].Metadata.Name == name {
			return &objs[i]
		}
	}
	return nil
}

// names returns the names of objs.
func names(objs []object) []string {
	var out []string
	for _, o := range objs {
		out = append(out, o.Metadata.Name)
	}
	return out
}

// podTemplates returns the pod templates of the Deployments and Jobs, by
// their owner.
func podTemplates(t *testing.T, objs []object) map[string]podTemplate {
	t.Helper()
	out := map[string]podTemplate{}
	for _, o := range objs {
		switch o.Kind {
		case "Deployment":
			out["Deployment/"+o.Metadata.Name] = spec[deploymentSpec](t, o).Template
		case "Job":
			out["Job/"+o.Metadata.Name] = spec[jobSpec](t, o).Template
		case "Pod", "StatefulSet", "DaemonSet", "ReplicaSet", "CronJob":
			t.Errorf("the manifests hold a %s, which the checks do not expect", o.Kind)
		}
	}
	return out
}

// rulesOf returns the rules of every Role bound to the service account name in
// namespace (the manifests' own namespace when empty).
func rulesOf(t *testing.T, objs []object, name, namespace string) []policyRule {
	t.Helper()
	var rules []policyRule
	for _, b := range ofKind(objs, "RoleBinding") {
		for _, s := range b.Subjects {
			ns := s.Namespace
			if ns == "" || ns == b.Metadata.Namespace {
				ns = ""
			}
			if s.Kind != "ServiceAccount" || s.Name != name || ns != namespace {
				continue
			}
			if b.RoleRef.Kind != "Role" {
				t.Errorf("RoleBinding %s binds a %s, want a Role of the namespace", b.Metadata.Name, b.RoleRef.Kind)
				continue
			}
			role := find(objs, "Role", b.RoleRef.Name)
			if role == nil {
				t.Errorf("RoleBinding %s binds the Role %s, which the manifests do not hold", b.Metadata.Name, b.RoleRef.Name)
				continue
			}
			rules = append(rules, role.Rules...)
		}
	}
	return rules
}

// sameRules reports whether got and want grant the same, ignoring the order of
// their lists.
func sameRules(got, want []policyRule) bool {
	norm := func(rules []policyRule) []string {
		var out []string
		for _, r := range rules {
			for _, l := range [][]string{r.APIGroups, r.Resources, r.ResourceNames, r.Verbs} {
				slices.Sort(l)
			}
			b, _ := json.Marshal(r)
			out = append(out, string(b))
		}
		slices.Sort(out)
		return out
	}
	return slices.Equal(norm(slices.Clone(got)), norm(slices.Clone(want)))
}

// verbsOn returns the verbs rules grant on resource, sorted.
func verbsOn(rules []policyRule, resource string) []string {
	var verbs []string
	for _, r := range rules {
		if slices.Contains(r.Resources, resource) {
			verbs = append(verbs, r.Verbs...)
		}
	}
	slices.Sort(verbs)
	return slices.Compact(verbs)
}

// caSecretName is the Secret the CA issuer reads: the CA's.
func caSecretName(t *testing.T, objs []object) string {
	t.Helper()
	var names []string
	for _, o := range ofKind(objs, "Issuer") {
		if s := spec[issuerSpec](t, o); s.CA != nil {
			names = append(names, s.CA.SecretName)
		}
	}
	if len(names) != 1 {
		t.Fatalf("the manifests hold %d CA issuers, want 1", len(names))
	}
	return names[0]
}

// fleetdContainer returns the pod's container named fleetd.
func fleetdContainer(t *testing.T, pod podSpec) container {
	t.Helper()
	return containerNamed(t, pod, "fleetd")
}

// containerNamed returns the pod's container of the name.
func containerNamed(t *testing.T, pod podSpec, name string) container {
	t.Helper()
	for _, c := range pod.Containers {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("the pod has no container %s: %d containers", name, len(pod.Containers))
	return container{}
}

// env returns the literal value of the container's variable name.
func env(c container, name string) string {
	for _, e := range c.Env {
		if e.Name == name {
			return e.Value
		}
	}
	return ""
}

// expandedEnv returns the literal value of the container's variable name with
// the references $(OTHER) to variables listed ahead of it filled in, as the
// kubelet fills them in.
func expandedEnv(c container, name string) string {
	var pairs []string
	for _, e := range c.Env {
		value := strings.NewReplacer(pairs...).Replace(e.Value)
		if e.Name == name {
			return value
		}
		pairs = append(pairs, "$("+e.Name+")", value)
	}
	return ""
}

// envFrom returns where the container's variable name takes its value from.
func envFrom(c container, name string) *envVarSource {
	for _, e := range c.Env {
		if e.Name == name {
			return e.ValueFrom
		}
	}
	return nil
}

// hasPort reports whether the container declares port.
func hasPort(c container, port int) bool {
	for _, p := range c.Ports {
		if p.ContainerPort == port {
			return true
		}
	}
	return false
}

// probesPort reports whether a probe's port, a number or a port's name, is
// port of the container.
func probesPort(c container, raw json.RawMessage, port int) bool {
	var n int
	if json.Unmarshal(raw, &n) == nil {
		return n == port
	}
	var name string
	if json.Unmarshal(raw, &name) != nil {
		return false
	}
	for _, p := range c.Ports {
		if p.Name == name {
			return p.ContainerPort == port
		}
	}
	return false
}

// dataMount returns where the container mounts the pod's persistent volume,
// and checks that the volume's claim is one of the manifests.
func dataMount(t *testing.T, objs []object, pod podSpec, c container) string {
	t.Helper()
	for _, v := range pod.Volumes {
		if v.PersistentVolumeClaim == nil {
			continue
		}
		if find(objs, "PersistentVolumeClaim", v.PersistentVolumeClaim.ClaimName) == nil {
			t.Errorf("the pod mounts the claim %s, which the manifests do not hold", v.PersistentVolumeClaim.ClaimName)
		}
		for _, m := range c.VolumeMounts {
			if m.Name == v.Name {
				return m.MountPath
			}
		}
	}
	t.Fatal("the container mounts no persistent volume")
	return ""
}

// within reports whether path is dir or below it.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

// subset reports whether every label of sub is in labels with the same value.
func subset(sub, labels map[string]string) bool {
	for k, v := range sub {
		if labels[k] != v {
			return false
		}
	}
	return true
}

// conditionTrue reports whether the object's status has the condition typ
// with status True.
func conditionTrue(t *testing.T, o object, typ string) bool {
	t.Helper()
	var status struct {
		Conditions []struct {
			Type   string `json:"type"`
			Status string `json:"status"`
		} `json:"conditions"`
	}
	if len(o.Status) == 0 {
		return false
	}
	if err := json.Unmarshal(o.Status, &status); err != nil {
		t.Fatalf("decoding the status of %s/%s: %v", o.Kind, o.Metadata.Name, err)
	}
	for _, c := range status.Conditions {
		if c.Type == typ {
			return c.Status == "True"
		}
	}
	return false
}

// parseOneCertificate parses PEM that holds exactly one certificate.
func parseOneCertificate(t *testing.T, data []byte) *x509.Certificate {
	t.Helper()
	block, rest := pem.Decode(data)
	if block == nil || block.Type != "CERTIFICATE" || strings.TrimSpace(string(rest)) != "" {
		t.Fatalf("not one PEM certificate: %q", data)
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("parsing the certificate: %v", err)
	}
	return cert
}

// pool is a certificate pool of the PEM certificates in caPEM.
func pool(t *testing.T, caPEM []byte) *x509.CertPool {
	t.Helper()
	p := x509.NewCertPool()
	if !p.AppendCertsFromPEM(caPEM) {
		t.Fatalf("no certificate in %q", caPEM)
	}
	return p
}

// randomHex returns n random bytes in hexadecimal.
func randomHex(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

// clone copies a map of values.
func clone(values map[string]string) map[string]string {
	out := make(map[string]string, len(values))
	for k, v := range values {
		out[k] = v
	}
	return out
}

// envOr returns the environment variable name, or fallback when it is empty.
func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

// ---------------------------------------------------------------------------
// The repository and make.
// ---------------------------------------------------------------------------

// makeSettings are the variables of make itself and of the cluster checks
// that the test process may have in its environment: each test sets the ones
// it means.
var makeSettings = []string{
	"MAKEFLAGS", "MAKELEVEL", "MFLAGS", "MAKEOVERRIDES",
	namespaceEnv, imageEnv, bootstrapImageEnv, routeHostEnv, brokerRouteHostEnv, adminEmailEnv, fleetctlEnv,
	registryImageEnv, registryRouteHostEnv, registryCredentialRouteHostEnv,
}
