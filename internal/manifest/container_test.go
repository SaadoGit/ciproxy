package manifest

import (
	"strings"
	"testing"
)

func TestContainer_DockerfileAndFallback(t *testing.T) {
	t.Run("dockerfile valid with default strict docker", func(t *testing.T) {
		m := mustParse(t, head+`
jobs:
  build:
    run: [make test]
    container:
      dockerfile: ci/Dockerfile.linux
`)
		jobs := mustExpand(t, m, "build")
		if len(jobs) != 1 {
			t.Fatalf("got %d jobs", len(jobs))
		}
		j := jobs[0]
		if j.Container == nil || j.Container.Dockerfile != "ci/Dockerfile.linux" || j.Container.Image != "" {
			t.Fatalf("container = %+v", j.Container)
		}
		if !j.Requires.Docker {
			t.Error("default container.dockerfile must imply requires.docker = true")
		}
	})

	t.Run("fallback native does not force requires.docker", func(t *testing.T) {
		m := mustParse(t, head+`
jobs:
  build:
    run: [make test]
    container:
      dockerfile: Dockerfile
      fallback: native
  boxed:
    run: [make test]
    container:
      image: golang:1.26
      fallback: native
`)
		for _, name := range []string{"build", "boxed"} {
			j := mustExpand(t, m, name)[0]
			if j.Requires.Docker {
				t.Errorf("%s: fallback: native must not force requires.docker", name)
			}
			if j.Container == nil || j.Container.Fallback != ContainerFallbackNative {
				t.Errorf("%s: container = %+v", name, j.Container)
			}
		}
	})

	t.Run("image hash unchanged when dockerfile and fallback omitted", func(t *testing.T) {
		m := mustParse(t, head+`
jobs:
  a:
    run: [echo ok]
    container:
      image: alpine:latest
`)
		j := mustExpand(t, m, "a")[0]
		raw := string(canonicalJSON(j))
		if !strings.Contains(raw, `"container":{"image":"alpine:latest"}`) {
			t.Fatalf("canonicalJSON changed for image-only container: %s", raw)
		}
	})

	bad := []struct {
		name string
		body string
		want string
	}{
		{
			name: "both image and dockerfile",
			body: "jobs:\n  a:\n    run: [x]\n    container: {image: alpine, dockerfile: Dockerfile}\n",
			want: "mutually exclusive",
		},
		{
			name: "neither image nor dockerfile",
			body: "jobs:\n  a:\n    run: [x]\n    container: {fallback: native}\n",
			want: "container.image: required (or set dockerfile)",
		},
		{
			name: "absolute dockerfile",
			body: "jobs:\n  a:\n    run: [x]\n    container: {dockerfile: /etc/Dockerfile}\n",
			want: "relative path",
		},
		{
			name: "escaping dockerfile",
			body: "jobs:\n  a:\n    run: [x]\n    container: {dockerfile: ../Dockerfile}\n",
			want: "stay inside the repository",
		},
		{
			name: "dot dockerfile",
			body: "jobs:\n  a:\n    run: [x]\n    container: {dockerfile: .}\n",
			want: "stay inside the repository",
		},
		{
			name: "backslash dockerfile",
			body: "jobs:\n  a:\n    run: [x]\n    container: {dockerfile: ci\\Dockerfile}\n",
			want: "relative path",
		},
		{
			name: "invalid fallback",
			body: "jobs:\n  a:\n    run: [x]\n    container: {image: alpine, fallback: podman}\n",
			want: "container.fallback",
		},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(head + tc.body))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want substring %q", err, tc.want)
			}
		})
	}
}
