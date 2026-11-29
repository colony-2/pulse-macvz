package servercli

import (
	"testing"
	"time"
)

func TestImageBuildRequestIgnoresControllerOnlySettings(t *testing.T) {
	o := capacityOptions{macBase: "all", macOS: 2, linux: 4, macDocker: -1}
	a, err := o.config("owner", "/first/state", "main", time.Second, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	b, err := o.config("owner", "/second/state", "main", 3*time.Second, 2*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	b.Logging.Directory = "/different/logs"
	if imageBuildRequest(a) != imageBuildRequest(b) {
		t.Fatal("controller settings forced image rebuild")
	}
	b.C2JVersion = "different-revision"
	if imageBuildRequest(a) == imageBuildRequest(b) {
		t.Fatal("software version did not invalidate build")
	}
}
