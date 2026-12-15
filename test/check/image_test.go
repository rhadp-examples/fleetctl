package check_test

import (
	"strings"
	"testing"

	"github.com/rhadp/fleetctl/internal/testutil"
)

// imageSettings are the variables of the Makefile that change how the two
// image targets build, which a test of them sets itself.
var imageSettings = append([]string{"AIB_IMAGE", "DISTRO", "HOST_METRICS", "NAMESPACE", "TAG"}, append(deviceSettings, makeSettings...)...)

// builds returns the lines of `make -n image` that run the image builder and
// the line of `make -n device-image` that runs caib, with vars given to make.
func builds(t *testing.T, vars ...string) (local []string, cluster string) {
	t.Helper()
	env := testutil.MakeEnv(imageSettings)
	out, stderr, exit := testutil.RunMake(t, env, dryRunTimeout, append([]string{"-n", "image", "DEVICE_TYPE=demo-a"}, vars...)...)
	if exit != 0 {
		t.Fatalf("make -n image: exit %d: %s", exit, stderr)
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "auto-image-builder.sh") {
			local = append(local, line)
		}
	}
	out, stderr, exit = testutil.RunMake(t, env, dryRunTimeout, append([]string{"-n", "device-image", "DEVICE_TYPE=demo-a", "NAMESPACE=ns"}, vars...)...)
	if exit != 0 {
		t.Fatalf("make -n device-image: exit %d: %s", exit, stderr)
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "caib image build") {
			cluster = line
		}
	}
	if len(local) != 2 || cluster == "" {
		t.Fatalf("make -n image runs the image builder %d times, want twice, and make -n device-image runs caib %v:\n%v\n%s", len(local), cluster != "", local, cluster)
	}
	return local, cluster
}

func TestImageAndDeviceImageBuildWithTheSameImageBuilderAndDistro(t *testing.T) {
	for _, tt := range []struct {
		name          string
		vars          []string
		image, distro string
	}{
		{"by default", nil, "quay.io/centos-sig-automotive/automotive-image-builder:1.3.8", "autosd"},
		{"as AIB_IMAGE and DISTRO say", []string{"AIB_IMAGE=example.invalid/aib:9", "DISTRO=autosd10-sig"}, "example.invalid/aib:9", "autosd10-sig"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			local, cluster := builds(t, tt.vars...)
			for _, line := range local {
				if !strings.Contains(line, "auto-image-builder.sh -c "+tt.image+" ") || !strings.Contains(line, " --distro "+tt.distro+" ") {
					t.Errorf("make image runs %q, want the image builder %s for %s", strings.TrimSpace(line), tt.image, tt.distro)
				}
			}
			if !strings.Contains(cluster, " --aib-image "+tt.image+" ") || !strings.Contains(cluster, " --distro "+tt.distro+" ") {
				t.Errorf("make device-image runs %q, want the image builder %s for %s", strings.TrimSpace(cluster), tt.image, tt.distro)
			}
		})
	}
}
