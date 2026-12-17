package check_test

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/rhadp/fleetctl/internal/testutil"
)

// manifest is one object of deploy/openshift/base, with the fields the check
// of the broker's manifests reads.
type manifest struct {
	Kind     string `yaml:"kind"`
	Metadata struct {
		Name        string            `yaml:"name"`
		Annotations map[string]string `yaml:"annotations"`
	} `yaml:"metadata"`
	Spec struct {
		// A Deployment's and a Job's.
		Replicas *int `yaml:"replicas"`
		Strategy struct {
			Type          string `yaml:"type"`
			RollingUpdate *struct {
				MaxSurge       any `yaml:"maxSurge"`
				MaxUnavailable any `yaml:"maxUnavailable"`
			} `yaml:"rollingUpdate"`
		} `yaml:"strategy"`
		Selector struct {
			MatchLabels map[string]string `yaml:"matchLabels"`
		} `yaml:"selector"`
		Template struct {
			Metadata struct {
				Labels map[string]string `yaml:"labels"`
			} `yaml:"metadata"`
			Spec manifestPod `yaml:"spec"`
		} `yaml:"template"`

		// A Service's. Its selector is read as raw YAML, since a
		// Deployment's selector is another shape under the same key.
		Ports []struct {
			Port       int    `yaml:"port"`
			TargetPort string `yaml:"targetPort"`
		} `yaml:"ports"`

		// A Certificate's.
		IsCA       bool     `yaml:"isCA"`
		CommonName string   `yaml:"commonName"`
		SecretName string   `yaml:"secretName"`
		DNSNames   []string `yaml:"dnsNames"`
		Usages     []string `yaml:"usages"`
		IssuerRef  struct {
			Name string `yaml:"name"`
			Kind string `yaml:"kind"`
		} `yaml:"issuerRef"`

		// An Issuer's.
		CA *struct {
			SecretName string `yaml:"secretName"`
		} `yaml:"ca"`

		// A Route's.
		Host string `yaml:"host"`
		To   struct {
			Kind string `yaml:"kind"`
			Name string `yaml:"name"`
		} `yaml:"to"`
		Port struct {
			TargetPort string `yaml:"targetPort"`
		} `yaml:"port"`
		TLS struct {
			Termination                   string `yaml:"termination"`
			InsecureEdgeTerminationPolicy string `yaml:"insecureEdgeTerminationPolicy"`
			Certificate                   string `yaml:"certificate"`
			Key                           string `yaml:"key"`
		} `yaml:"tls"`
	} `yaml:"spec"`

	// serviceSelector is a Service's spec.selector.
	serviceSelector map[string]string
}

type manifestPod struct {
	AutomountServiceAccountToken *bool `yaml:"automountServiceAccountToken"`
	SecurityContext              struct {
		RunAsNonRoot   *bool  `yaml:"runAsNonRoot"`
		RunAsUser      *int64 `yaml:"runAsUser"`
		SeccompProfile struct {
			Type string `yaml:"type"`
		} `yaml:"seccompProfile"`
	} `yaml:"securityContext"`
	Containers []manifestContainer `yaml:"containers"`
	Volumes    []struct {
		Name   string `yaml:"name"`
		Secret *struct {
			SecretName string `yaml:"secretName"`
			Optional   *bool  `yaml:"optional"`
			Items      []struct {
				Key  string `yaml:"key"`
				Path string `yaml:"path"`
			} `yaml:"items"`
		} `yaml:"secret"`
		ConfigMap *struct {
			Name  string `yaml:"name"`
			Items []struct {
				Key  string `yaml:"key"`
				Path string `yaml:"path"`
			} `yaml:"items"`
		} `yaml:"configMap"`
	} `yaml:"volumes"`
}

type manifestContainer struct {
	Name    string   `yaml:"name"`
	Image   string   `yaml:"image"`
	Command []string `yaml:"command"`
	Args    []string `yaml:"args"`
	Env     []struct {
		Name  string `yaml:"name"`
		Value string `yaml:"value"`
	} `yaml:"env"`
	Ports []struct {
		Name          string `yaml:"name"`
		ContainerPort int    `yaml:"containerPort"`
	} `yaml:"ports"`
	ReadinessProbe struct {
		HTTPGet struct {
			Path string `yaml:"path"`
			Port string `yaml:"port"`
		} `yaml:"httpGet"`
	} `yaml:"readinessProbe"`
	Resources struct {
		Requests map[string]string `yaml:"requests"`
		Limits   map[string]string `yaml:"limits"`
	} `yaml:"resources"`
	SecurityContext struct {
		AllowPrivilegeEscalation *bool  `yaml:"allowPrivilegeEscalation"`
		ReadOnlyRootFilesystem   *bool  `yaml:"readOnlyRootFilesystem"`
		Privileged               *bool  `yaml:"privileged"`
		RunAsUser                *int64 `yaml:"runAsUser"`
		Capabilities             struct {
			Add  []string `yaml:"add"`
			Drop []string `yaml:"drop"`
		} `yaml:"capabilities"`
	} `yaml:"securityContext"`
	VolumeMounts []struct {
		Name      string `yaml:"name"`
		MountPath string `yaml:"mountPath"`
		ReadOnly  bool   `yaml:"readOnly"`
	} `yaml:"volumeMounts"`
}

// baseManifests reads the objects of the files that the kustomization of
// deploy/openshift/base lists as its resources.
func baseManifests(t *testing.T) []manifest {
	t.Helper()
	dir := filepath.Join(testutil.RepoRoot(t), "deploy", "openshift", "base")
	raw, err := os.ReadFile(filepath.Join(dir, "kustomization.yaml"))
	if err != nil {
		t.Fatalf("read the base's kustomization: %v", err)
	}
	var kustomization struct {
		Resources []string `yaml:"resources"`
	}
	if err := yaml.Unmarshal(raw, &kustomization); err != nil {
		t.Fatalf("the base's kustomization: %v", err)
	}
	var objs []manifest
	for _, name := range kustomization.Resources {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("the base lists %s: %v", name, err)
		}
		dec := yaml.NewDecoder(bytes.NewReader(raw))
		for {
			var node yaml.Node
			if err := dec.Decode(&node); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			var m manifest
			if err := node.Decode(&m); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if m.Kind == "" {
				continue
			}
			if m.Kind == "Service" {
				var service struct {
					Spec struct {
						Selector map[string]string `yaml:"selector"`
					} `yaml:"spec"`
				}
				if err := node.Decode(&service); err != nil {
					t.Fatalf("%s: Service %s: %v", name, m.Metadata.Name, err)
				}
				m.serviceSelector = service.Spec.Selector
			}
			objs = append(objs, m)
		}
	}
	return objs
}

// manifestOf returns the object of a kind and name, and fails the test when
// the base does not hold it.
func manifestOf(t *testing.T, objs []manifest, kind, name string) manifest {
	t.Helper()
	for _, o := range objs {
		if o.Kind == kind && o.Metadata.Name == name {
			return o
		}
	}
	t.Fatalf("deploy/openshift/base holds no %s %s", kind, name)
	return manifest{}
}

// onlyContainer returns the one container of a pod.
func onlyContainer(t *testing.T, owner string, pod manifestPod) manifestContainer {
	t.Helper()
	if len(pod.Containers) != 1 {
		t.Fatalf("%s has %d containers, want 1", owner, len(pod.Containers))
	}
	return pod.Containers[0]
}

// setting returns the value of a container's variable, with the references
// $(NAME) to variables listed ahead of it filled in, as the kubelet does.
func setting(c manifestContainer, name string) string {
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

// secretFile says which key of which Secret the container reads at file: the
// volume the file is mounted from must be a Secret mounted read-only.
func secretFile(t *testing.T, owner string, pod manifestPod, c manifestContainer, file string) (secret, key string) {
	t.Helper()
	for _, m := range c.VolumeMounts {
		if path.Dir(file) != path.Clean(m.MountPath) {
			continue
		}
		for _, v := range pod.Volumes {
			if v.Name != m.Name {
				continue
			}
			if v.Secret == nil {
				t.Fatalf("%s: %s is on the volume %s, which is no Secret", owner, file, v.Name)
			}
			if !m.ReadOnly {
				t.Errorf("%s mounts the Secret %s writable", owner, v.Secret.SecretName)
			}
			key = path.Base(file)
			for _, item := range v.Secret.Items {
				if item.Path == key {
					return v.Secret.SecretName, item.Key
				}
			}
			if len(v.Secret.Items) > 0 {
				t.Fatalf("%s: the volume %s holds no file %s", owner, v.Name, key)
			}
			return v.Secret.SecretName, key
		}
	}
	t.Fatalf("%s: %q is in no mounted volume", owner, file)
	return "", ""
}

// subsetOf reports whether every label of sub is in labels with its value.
func subsetOf(sub, labels map[string]string) bool {
	for k, v := range sub {
		if labels[k] != v {
			return false
		}
	}
	return len(sub) > 0
}

func TestTheBaseManifestsDeployTheBrokerBesideTheFleetService(t *testing.T) {
	objs := baseManifests(t)
	fleetd := manifestOf(t, objs, "Deployment", "fleetd")
	fleetdPod := fleetd.Spec.Template.Spec
	fleetdContainer := onlyContainer(t, "the Deployment fleetd", fleetdPod)

	// The fleet service's issuer: the one that signs the device certificates.
	issuer := manifestOf(t, objs, "Issuer", setting(fleetdContainer, "FLEETD_SIGNER_ISSUER"))
	if issuer.Spec.CA == nil {
		t.Fatalf("the fleet service's issuer %s is no CA issuer", issuer.Metadata.Name)
	}

	// The Deployment: `fleetd broker` from the fleet service's image, as
	// restricted-v2 admits it, with its three files from Secrets.
	broker := manifestOf(t, objs, "Deployment", "fleetd-broker")
	pod := broker.Spec.Template.Spec
	c := onlyContainer(t, "the Deployment fleetd-broker", pod)
	if c.Image != fleetdContainer.Image {
		t.Errorf("the broker runs the image %q, want the fleet service's %q", c.Image, fleetdContainer.Image)
	}
	if !slices.Equal(c.Args, []string{"broker"}) || len(c.Command) > 0 {
		t.Errorf("the broker runs command %v args %v, want the image's fleetd with broker", c.Command, c.Args)
	}
	if broker.Spec.Replicas == nil || *broker.Spec.Replicas != 1 {
		t.Errorf("the broker's replicas = %v, want 1: the list of devices is in one broker's memory", broker.Spec.Replicas)
	}
	if sc := pod.SecurityContext; sc.RunAsNonRoot == nil || !*sc.RunAsNonRoot || sc.RunAsUser != nil || sc.SeccompProfile.Type != "RuntimeDefault" {
		t.Errorf("the broker's pod securityContext is %+v, want runAsNonRoot, no user id and seccomp RuntimeDefault", sc)
	}
	if sc := c.SecurityContext; sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation ||
		(sc.Privileged != nil && *sc.Privileged) || sc.RunAsUser != nil ||
		!slices.Contains(sc.Capabilities.Drop, "ALL") || len(sc.Capabilities.Add) > 0 {
		t.Errorf("the broker's container securityContext is %+v, want no privilege escalation, no user id and every capability dropped", sc)
	}
	const brokerPort = 8883
	if addr := setting(c, "FLEETD_BROKER_ADDR"); addr != "" && addr != ":8883" && addr != "0.0.0.0:8883" {
		t.Errorf("FLEETD_BROKER_ADDR = %q, want port 8883 of every interface", addr)
	}
	portName := ""
	for _, p := range c.Ports {
		if p.ContainerPort == brokerPort {
			portName = p.Name
		}
	}
	if portName == "" {
		t.Errorf("the broker's container declares no named port %d: %+v", brokerPort, c.Ports)
	}

	certSecret, certKey := secretFile(t, "the broker", pod, c, setting(c, "FLEETD_BROKER_CERT_FILE"))
	keySecret, keyKey := secretFile(t, "the broker", pod, c, setting(c, "FLEETD_BROKER_KEY_FILE"))
	caSecret, caKey := secretFile(t, "the broker", pod, c, setting(c, "FLEETD_CA_CERT_FILE"))
	if certSecret != keySecret || certKey != "tls.crt" || keyKey != "tls.key" {
		t.Errorf("the broker reads its certificate from %s of %s and its key from %s of %s, want tls.crt and tls.key of one Secret",
			certKey, certSecret, keyKey, keySecret)
	}
	if caSecret != issuer.Spec.CA.SecretName || caKey != "ca.crt" {
		t.Errorf("the broker trusts %s of the Secret %s, want ca.crt of the CA's Secret %s", caKey, caSecret, issuer.Spec.CA.SecretName)
	}
	for _, v := range pod.Volumes {
		if v.Secret == nil || v.Secret.SecretName != issuer.Spec.CA.SecretName {
			continue
		}
		if len(v.Secret.Items) != 1 || v.Secret.Items[0].Key != "ca.crt" {
			t.Errorf("the broker mounts %+v of the CA's Secret, want its ca.crt alone: never the CA's key", v.Secret.Items)
		}
	}

	// The Service: the broker's pods, and no others, on 8883.
	service := manifestOf(t, objs, "Service", "fleetd-broker")
	if !subsetOf(service.serviceSelector, broker.Spec.Template.Metadata.Labels) {
		t.Errorf("the Service selects %v, which the broker's pod (%v) does not carry", service.serviceSelector, broker.Spec.Template.Metadata.Labels)
	}
	if subsetOf(service.serviceSelector, fleetd.Spec.Template.Metadata.Labels) {
		t.Errorf("the Service's selector %v takes the fleet service's pod as well", service.serviceSelector)
	}
	if subsetOf(manifestOf(t, objs, "Service", "fleetd").serviceSelector, broker.Spec.Template.Metadata.Labels) ||
		subsetOf(fleetd.Spec.Selector.MatchLabels, broker.Spec.Template.Metadata.Labels) {
		t.Errorf("the fleet service's Service or Deployment selects the broker's pod (%v)", broker.Spec.Template.Metadata.Labels)
	}
	if len(service.Spec.Ports) != 1 || service.Spec.Ports[0].Port != brokerPort ||
		(service.Spec.Ports[0].TargetPort != portName && service.Spec.Ports[0].TargetPort != "8883") {
		t.Errorf("the Service's ports are %+v, want 8883 alone, leading to the broker's port", service.Spec.Ports)
	}

	// The Route: TLS passes through the router to that Service, so that the
	// broker sees the device's certificate.
	route := manifestOf(t, objs, "Route", "fleetd-broker")
	if route.Spec.To.Kind != "Service" || route.Spec.To.Name != service.Metadata.Name {
		t.Errorf("the Route leads to %s %s, want the Service %s", route.Spec.To.Kind, route.Spec.To.Name, service.Metadata.Name)
	}
	if route.Spec.TLS.Termination != "passthrough" {
		t.Errorf("the Route's TLS termination is %q, want passthrough", route.Spec.TLS.Termination)
	}
	if p := route.Spec.TLS.InsecureEdgeTerminationPolicy; p != "" && p != "None" {
		t.Errorf("the Route's insecureEdgeTerminationPolicy is %q, want none", p)
	}
	if route.Spec.Host == "" || route.Spec.Host == manifestOf(t, objs, "Route", "fleetd").Spec.Host {
		t.Errorf("the Route's host is %q, want one of its own: the router tells the two routes apart by it", route.Spec.Host)
	}

	// The two Certificates, under the fleet service's issuer.
	var server, client *manifest
	for i, o := range objs {
		if o.Kind != "Certificate" || o.Spec.IsCA {
			continue
		}
		if o.Spec.IssuerRef.Name != issuer.Metadata.Name || o.Spec.IssuerRef.Kind != "Issuer" {
			t.Errorf("the Certificate %s is issued by %s %s, want the fleet service's Issuer %s",
				o.Metadata.Name, o.Spec.IssuerRef.Kind, o.Spec.IssuerRef.Name, issuer.Metadata.Name)
		}
		switch o.Spec.SecretName {
		case certSecret:
			server = &objs[i]
		default:
			if o.Spec.CommonName == "fleet-service" {
				client = &objs[i]
			}
		}
	}
	if server == nil {
		t.Fatalf("no Certificate writes the Secret %s the broker reads its certificate from", certSecret)
	}
	if client == nil {
		t.Fatal("no Certificate has the common name fleet-service")
	}
	for _, name := range []string{service.Metadata.Name, route.Spec.Host} {
		if !slices.Contains(server.Spec.DNSNames, name) {
			t.Errorf("the broker's certificate names %v, want %s among them", server.Spec.DNSNames, name)
		}
	}
	if !slices.Contains(server.Spec.Usages, "server auth") || slices.Contains(server.Spec.Usages, "client auth") {
		t.Errorf("the broker's certificate has the usages %v, want server auth and not client auth", server.Spec.Usages)
	}
	if !slices.Contains(client.Spec.Usages, "client auth") || slices.Contains(client.Spec.Usages, "server auth") {
		t.Errorf("the fleet service's client certificate has the usages %v, want client auth and not server auth", client.Spec.Usages)
	}
	if client.Spec.SecretName == certSecret || client.Spec.SecretName == issuer.Spec.CA.SecretName {
		t.Errorf("the fleet service's client certificate writes the Secret %s, want one of its own", client.Spec.SecretName)
	}

	// The fleet service: the broker through the Service under a name of the
	// broker's certificate, its client certificate, and the route's host as
	// the address it tells the devices.
	if got, want := setting(fleetdContainer, "FLEETD_BROKER_URL"), "tls://"+service.Metadata.Name+":8883"; got != want {
		t.Errorf("FLEETD_BROKER_URL = %q, want %q", got, want)
	}
	if got, want := setting(fleetdContainer, "FLEETD_BROKER_PUBLIC_URL"), "tls://"+route.Spec.Host+":443"; got != want {
		t.Errorf("FLEETD_BROKER_PUBLIC_URL = %q, want %q: the route's host on the router's port", got, want)
	}
	for name, wantKey := range map[string]string{"FLEETD_BROKER_CLIENT_CERT_FILE": "tls.crt", "FLEETD_BROKER_CLIENT_KEY_FILE": "tls.key"} {
		secret, key := secretFile(t, "the fleet service", fleetdPod, fleetdContainer, setting(fleetdContainer, name))
		if secret != client.Spec.SecretName || key != wantKey {
			t.Errorf("%s is %s of the Secret %s, want %s of the client certificate's Secret %s", name, key, secret, wantKey, client.Spec.SecretName)
		}
	}

	// The one-time Job cannot change once it exists: the broker's settings
	// are the Deployment's alone.
	job := manifestOf(t, objs, "Job", "fleetd-bootstrap")
	for _, e := range onlyContainer(t, "the Job", job.Spec.Template.Spec).Env {
		if strings.HasPrefix(e.Name, "FLEETD_BROKER_") {
			t.Errorf("the Job fleetd-bootstrap is given %s", e.Name)
		}
	}
}

// The names of the registry front's objects, and its two ports.
const (
	frontName           = "fleetreg"
	frontCredentialName = "fleetreg-credential"
	frontRegistryPort   = 8884
	frontCredentialPort = 8885
)

// front is the registry front's Deployment in the base, with its pod and
// its one container.
type front struct {
	objs       []manifest
	deployment manifest
	pod        manifestPod
	container  manifestContainer
}

func frontOf(t *testing.T) front {
	t.Helper()
	objs := baseManifests(t)
	d := manifestOf(t, objs, "Deployment", frontName)
	return front{objs, d, d.Spec.Template.Spec, onlyContainer(t, "the Deployment fleetreg", d.Spec.Template.Spec)}
}

// portName is the name of the container's port number, and "" without one.
func (f front) portName(number int) string {
	for _, p := range f.container.Ports {
		if p.ContainerPort == number {
			return p.Name
		}
	}
	return ""
}

func TestTheBaseManifestsRunTheRegistryFrontAsTwoRestrictedReplicas(t *testing.T) {
	f := frontOf(t)
	if f.container.Image != frontName {
		t.Errorf("the front runs the image %q, want the one named fleetreg, which an overlay sets", f.container.Image)
	}
	if len(f.container.Command) > 0 || len(f.container.Args) > 0 {
		t.Errorf("the front runs command %v args %v, want the image's fleetreg alone", f.container.Command, f.container.Args)
	}
	if f.deployment.Spec.Replicas == nil || *f.deployment.Spec.Replicas != 2 {
		t.Errorf("the front's replicas = %v, want 2", f.deployment.Spec.Replicas)
	}
	if got := f.deployment.Spec.Strategy.Type; got != "RollingUpdate" {
		t.Errorf("the front's strategy is %q, want RollingUpdate", got)
	}
	// The cluster fills in a rolling update the manifest leaves out, and oc
	// apply then reports the Deployment configured each time it is applied
	// unchanged.
	if u := f.deployment.Spec.Strategy.RollingUpdate; u == nil || u.MaxSurge == nil || u.MaxUnavailable == nil {
		t.Errorf("the front's rolling update is %+v, want its maxSurge and maxUnavailable given", u)
	}
	if !subsetOf(f.deployment.Spec.Selector.MatchLabels, f.deployment.Spec.Template.Metadata.Labels) {
		t.Errorf("the front's selector %v does not select its pod (%v)", f.deployment.Spec.Selector.MatchLabels, f.deployment.Spec.Template.Metadata.Labels)
	}
	for _, other := range []string{"fleetd", "fleetd-broker"} {
		if subsetOf(f.deployment.Spec.Selector.MatchLabels, manifestOf(t, f.objs, "Deployment", other).Spec.Template.Metadata.Labels) {
			t.Errorf("the front's selector %v takes the pod of the Deployment %s", f.deployment.Spec.Selector.MatchLabels, other)
		}
	}

	// The restrictions the broker's pod has.
	if sc := f.pod.SecurityContext; sc.RunAsNonRoot == nil || !*sc.RunAsNonRoot || sc.RunAsUser != nil || sc.SeccompProfile.Type != "RuntimeDefault" {
		t.Errorf("the front's pod securityContext is %+v, want runAsNonRoot, no user id and seccomp RuntimeDefault", sc)
	}
	sc := f.container.SecurityContext
	if sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation || (sc.Privileged != nil && *sc.Privileged) || sc.RunAsUser != nil ||
		!slices.Contains(sc.Capabilities.Drop, "ALL") || len(sc.Capabilities.Add) > 0 {
		t.Errorf("the front's container securityContext is %+v, want no privilege escalation, no user id and every capability dropped", sc)
	}
	if sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem {
		t.Error("the front's root filesystem is not read-only")
	}
	if a := f.pod.AutomountServiceAccountToken; a == nil || *a {
		t.Error("the front's pod mounts a service account token: it asks nothing of the cluster's API")
	}
	for _, kind := range []string{"cpu", "memory"} {
		if f.container.Resources.Requests[kind] == "" || f.container.Resources.Limits[kind] == "" {
			t.Errorf("the front has no %s request and limit", kind)
		}
	}
	for _, m := range f.container.VolumeMounts {
		if !m.ReadOnly {
			t.Errorf("the front mounts %s writable at %s: it writes nothing", m.Name, m.MountPath)
		}
	}

	// Ready is what /healthz of the registry port says: the list was read.
	registry := f.portName(frontRegistryPort)
	if registry == "" || f.portName(frontCredentialPort) == "" {
		t.Fatalf("the front's container declares no named ports %d and %d: %+v", frontRegistryPort, frontCredentialPort, f.container.Ports)
	}
	if probe := f.container.ReadinessProbe.HTTPGet; probe.Path != "/healthz" || (probe.Port != registry && probe.Port != "8884") {
		t.Errorf("the front's readiness probe is GET %s of the port %s, want /healthz of the registry port", probe.Path, probe.Port)
	}
	for name, want := range map[string]string{"FLEETREG_REGISTRY_ADDR": ":8884", "FLEETREG_CREDENTIAL_ADDR": ":8885"} {
		if got := setting(f.container, name); got != "" && got != want && got != "0.0.0.0"+want {
			t.Errorf("%s = %q, want port %s of every interface", name, got, want[1:])
		}
	}
	if got, want := setting(f.container, "FLEETREG_BROKER_URL"), "tls://"+manifestOf(t, f.objs, "Service", "fleetd-broker").Metadata.Name+":8883"; got != want {
		t.Errorf("FLEETREG_BROKER_URL = %q, want %q", got, want)
	}
}

func TestTheBaseManifestsPublishTheRegistryFrontThroughAnEdgeAndAPassthroughRoute(t *testing.T) {
	f := frontOf(t)
	service := manifestOf(t, f.objs, "Service", frontName)
	if !subsetOf(service.serviceSelector, f.deployment.Spec.Template.Metadata.Labels) {
		t.Errorf("the Service selects %v, which the front's pod (%v) does not carry", service.serviceSelector, f.deployment.Spec.Template.Metadata.Labels)
	}
	for _, other := range []string{"fleetd", "fleetd-broker"} {
		if subsetOf(service.serviceSelector, manifestOf(t, f.objs, "Deployment", other).Spec.Template.Metadata.Labels) ||
			subsetOf(manifestOf(t, f.objs, "Service", other).serviceSelector, f.deployment.Spec.Template.Metadata.Labels) {
			t.Errorf("the front's Service and the one of %s select each other's pods", other)
		}
	}
	// The Service's ports by their number, each leading to the container's.
	target := map[int]string{}
	for _, p := range service.Spec.Ports {
		target[p.Port] = p.TargetPort
	}
	if len(target) != 2 || target[frontRegistryPort] != f.portName(frontRegistryPort) || target[frontCredentialPort] != f.portName(frontCredentialPort) {
		t.Fatalf("the Service's ports are %+v, want 8884 and 8885, each leading to the front's port of that number", service.Spec.Ports)
	}

	// Registry requests: TLS ends at the router, with the router's own
	// certificate, and a blob may take as long as an hour.
	edge := manifestOf(t, f.objs, "Route", frontName)
	if edge.Spec.To.Kind != "Service" || edge.Spec.To.Name != frontName || edge.Spec.Port.TargetPort != target[frontRegistryPort] {
		t.Errorf("the Route fleetreg leads to %s %s port %s, want the Service fleetreg's registry port", edge.Spec.To.Kind, edge.Spec.To.Name, edge.Spec.Port.TargetPort)
	}
	if edge.Spec.TLS.Termination != "edge" || edge.Spec.TLS.InsecureEdgeTerminationPolicy != "None" {
		t.Errorf("the Route fleetreg's TLS is %+v, want edge with insecure traffic refused", edge.Spec.TLS)
	}
	if edge.Spec.TLS.Certificate != "" || edge.Spec.TLS.Key != "" {
		t.Error("the Route fleetreg holds a certificate: it is served with the router's")
	}
	for name := range edge.Metadata.Annotations {
		if strings.HasPrefix(name, "cert-manager.io/") {
			t.Errorf("the Route fleetreg asks cert-manager for a certificate (%s): devices must trust it without the fleet's CA", name)
		}
	}
	if got := edge.Metadata.Annotations["haproxy.router.openshift.io/timeout"]; got != "1h" {
		t.Errorf("the Route fleetreg's timeout annotation is %q, want 1h", got)
	}

	// Credential requests: TLS passes through, so that the front reads the
	// device's certificate.
	through := manifestOf(t, f.objs, "Route", frontCredentialName)
	if through.Spec.To.Kind != "Service" || through.Spec.To.Name != frontName || through.Spec.Port.TargetPort != target[frontCredentialPort] {
		t.Errorf("the Route fleetreg-credential leads to %s %s port %s, want the Service fleetreg's credential port", through.Spec.To.Kind, through.Spec.To.Name, through.Spec.Port.TargetPort)
	}
	if through.Spec.TLS.Termination != "passthrough" {
		t.Errorf("the Route fleetreg-credential's TLS termination is %q, want passthrough", through.Spec.TLS.Termination)
	}
	if p := through.Spec.TLS.InsecureEdgeTerminationPolicy; p != "" && p != "None" {
		t.Errorf("the Route fleetreg-credential's insecureEdgeTerminationPolicy is %q, want none", p)
	}
	hosts := map[string]bool{}
	for _, o := range f.objs {
		if o.Kind == "Route" {
			if o.Spec.Host == "" || hosts[o.Spec.Host] {
				t.Errorf("the Route %s has the host %q, want one of its own", o.Metadata.Name, o.Spec.Host)
			}
			hosts[o.Spec.Host] = true
		}
	}
}

func TestTheBaseManifestsGiveTheRegistryFrontItsCertificatesUnderTheFleetsCA(t *testing.T) {
	f := frontOf(t)
	issuer := manifestOf(t, f.objs, "Issuer", "fleetd-ca")
	if issuer.Spec.CA == nil {
		t.Fatal("the Issuer fleetd-ca is no CA issuer")
	}
	server := manifestOf(t, f.objs, "Certificate", frontCredentialName)
	client := manifestOf(t, f.objs, "Certificate", "fleetreg-broker-client")
	for _, c := range []manifest{server, client} {
		if c.Spec.IsCA || c.Spec.IssuerRef.Kind != "Issuer" || c.Spec.IssuerRef.Name != issuer.Metadata.Name {
			t.Errorf("the Certificate %s: isCA %v, issuerRef %+v; want a leaf under the Issuer fleetd-ca", c.Metadata.Name, c.Spec.IsCA, c.Spec.IssuerRef)
		}
	}
	if host := manifestOf(t, f.objs, "Route", frontCredentialName).Spec.Host; !slices.Equal(server.Spec.DNSNames, []string{host}) {
		t.Errorf("the credential endpoint's certificate names %v, want the host of its Route, %s, alone", server.Spec.DNSNames, host)
	}
	if !slices.Contains(server.Spec.Usages, "server auth") || slices.Contains(server.Spec.Usages, "client auth") {
		t.Errorf("the credential endpoint's certificate has the usages %v, want server auth and not client auth", server.Spec.Usages)
	}
	if client.Spec.CommonName != "fleet-registry" {
		t.Errorf("the front's broker client certificate has the common name %q, want fleet-registry", client.Spec.CommonName)
	}
	if !slices.Contains(client.Spec.Usages, "client auth") || slices.Contains(client.Spec.Usages, "server auth") {
		t.Errorf("the front's broker client certificate has the usages %v, want client auth and not server auth", client.Spec.Usages)
	}
	secrets := map[string]bool{}
	for _, o := range f.objs {
		if o.Kind == "Certificate" {
			if secrets[o.Spec.SecretName] {
				t.Errorf("two Certificates write the Secret %s", o.Spec.SecretName)
			}
			secrets[o.Spec.SecretName] = true
		}
	}

	// The pod reads each from the Secret cert-manager writes it to, and of
	// the CA its certificate alone.
	for name, want := range map[string]struct{ secret, key string }{
		"FLEETREG_TLS_CERT_FILE":           {server.Spec.SecretName, "tls.crt"},
		"FLEETREG_TLS_KEY_FILE":            {server.Spec.SecretName, "tls.key"},
		"FLEETREG_BROKER_CLIENT_CERT_FILE": {client.Spec.SecretName, "tls.crt"},
		"FLEETREG_BROKER_CLIENT_KEY_FILE":  {client.Spec.SecretName, "tls.key"},
		"FLEETREG_CA_FILE":                 {issuer.Spec.CA.SecretName, "ca.crt"},
	} {
		secret, key := secretFile(t, "the front", f.pod, f.container, setting(f.container, name))
		if secret != want.secret || key != want.key {
			t.Errorf("%s is %s of the Secret %s, want %s of %s", name, key, secret, want.key, want.secret)
		}
	}
	for _, v := range f.pod.Volumes {
		if v.Secret != nil && v.Secret.SecretName == issuer.Spec.CA.SecretName && (len(v.Secret.Items) != 1 || v.Secret.Items[0].Key != "ca.crt") {
			t.Errorf("the front mounts %+v of the CA's Secret, want its ca.crt alone: never the CA's key", v.Secret.Items)
		}
	}
}

func TestTheBaseManifestsMountTheOperatorsTwoSecretsInTheRegistryFrontAndCreateNeither(t *testing.T) {
	f := frontOf(t)
	for name, want := range map[string]struct{ secret, key string }{
		"FLEETREG_UPSTREAM_CREDENTIALS_FILE": {"fleetreg-upstream", "credentials.json"},
		"FLEETREG_SIGNING_KEY_FILE":          {"fleetreg-signing-key", "key"},
	} {
		secret, key := secretFile(t, "the front", f.pod, f.container, setting(f.container, name))
		if secret != want.secret || key != want.key {
			t.Errorf("%s is %s of the Secret %s, want %s of %s", name, key, secret, want.key, want.secret)
		}
		for _, o := range f.objs {
			if o.Kind == "Secret" && o.Metadata.Name == want.secret {
				t.Errorf("the base holds the Secret %s: it is the operator's to create", want.secret)
			}
		}
		for _, v := range f.pod.Volumes {
			if v.Secret != nil && v.Secret.SecretName == want.secret && v.Secret.Optional != nil && *v.Secret.Optional {
				t.Errorf("the front mounts the Secret %s as optional: it must not start without it", want.secret)
			}
		}
	}
}

func TestTheBaseManifestsGiveTheRegistryFrontTheClustersServiceCAAsItsUpstreamCA(t *testing.T) {
	f := frontOf(t)
	// The service CA operator fills a ConfigMap so annotated with the CA
	// of the cluster's services, the internal registry's among them.
	var injected []string
	for _, o := range f.objs {
		if o.Kind == "ConfigMap" && o.Metadata.Annotations["service.beta.openshift.io/inject-cabundle"] == "true" {
			injected = append(injected, o.Metadata.Name)
		}
	}
	if len(injected) != 1 {
		t.Fatalf("the base holds the ConfigMaps %v annotated for the service CA, want one", injected)
	}

	file := setting(f.container, "FLEETREG_UPSTREAM_CA_FILE")
	if file == "" {
		t.Fatal("the front has no FLEETREG_UPSTREAM_CA_FILE")
	}
	found := false
	for _, m := range f.container.VolumeMounts {
		if path.Clean(m.MountPath) != path.Dir(file) {
			continue
		}
		for _, v := range f.pod.Volumes {
			if v.Name != m.Name {
				continue
			}
			if v.ConfigMap == nil || v.ConfigMap.Name != injected[0] {
				t.Fatalf("FLEETREG_UPSTREAM_CA_FILE %s is on the volume %s, which is not the ConfigMap %s", file, v.Name, injected[0])
			}
			if !m.ReadOnly {
				t.Errorf("the front mounts the ConfigMap %s writable", injected[0])
			}
			for _, item := range v.ConfigMap.Items {
				found = found || item.Key == "service-ca.crt" && item.Path == path.Base(file)
			}
		}
	}
	if !found {
		t.Errorf("FLEETREG_UPSTREAM_CA_FILE %s is not the key service-ca.crt of a mounted ConfigMap %s", file, injected[0])
	}

	// The operator still creates two Secrets for the front and no more:
	// every other volume is made by the base or by cert-manager for it.
	made := map[string]bool{}
	for _, o := range f.objs {
		switch o.Kind {
		case "Secret", "ConfigMap":
			made[o.Metadata.Name] = true
		case "Certificate":
			made[o.Spec.SecretName] = true
		}
	}
	var operators []string
	for _, v := range f.pod.Volumes {
		switch {
		case v.Secret != nil && !made[v.Secret.SecretName]:
			operators = append(operators, v.Secret.SecretName)
		case v.ConfigMap != nil && !made[v.ConfigMap.Name]:
			operators = append(operators, v.ConfigMap.Name)
		}
	}
	slices.Sort(operators)
	if want := []string{"fleetreg-signing-key", "fleetreg-upstream"}; !slices.Equal(operators, want) {
		t.Errorf("the front mounts %v that no manifest makes, want %v alone", operators, want)
	}
}
