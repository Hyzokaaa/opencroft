package agent

import (
	"context"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Hyzokaaa/opencroft/internal/certificate/infrastructure/pem"
	instanceEntities "github.com/Hyzokaaa/opencroft/internal/instance/domain/entities"
	"github.com/Hyzokaaa/opencroft/internal/instance/infrastructure/runtime"
	routeMemory "github.com/Hyzokaaa/opencroft/internal/route/infrastructure/memory"
	"github.com/Hyzokaaa/opencroft/internal/shared/host"
)

// slowHost is a host whose commands take a moment and stop when whoever asked
// for them is gone, the way a real one does: an image is downloaded, and the
// download is killed with the request it belonged to.
type slowHost struct {
	*host.Fake
}

func (h slowHost) Run(ctx context.Context, name string, args ...string) (host.Output, error) {
	select {
	case <-ctx.Done():
		return host.Output{}, ctx.Err()
	case <-time.After(20 * time.Millisecond):
	}
	return h.Fake.Run(ctx, name, args...)
}

// agentOnASocket is a real agent behind a real socket, reached by the client
// the CLI uses. The bug these tests are for lived in the conversation between
// the two, where a recorder standing in for the connection cannot see it.
func agentOnASocket(t *testing.T) (*Client, *host.Fake) {
	t.Helper()
	fake := host.NewFake()
	h := slowHost{fake}
	server := NewServer(
		runtime.NewCLIInstanceRepository(h, "lxc", runtime.FlavorLXD),
		routeMemory.NewMemoryRouteRepository(),
		pem.NewDemoCertificateRepository(),
		h,
		"lxd",
		"test",
		"lxc",
	)

	socket := filepath.Join(t.TempDir(), "agent.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	serving := &http.Server{Handler: server.Handler()}
	go func() { _ = serving.Serve(listener) }()
	t.Cleanup(func() { _ = serving.Close() })

	client, err := Dial(socket, "test")
	if err != nil {
		t.Fatal(err)
	}
	return client, fake
}

func aContainerToMake() *instanceEntities.Instance {
	return instanceEntities.NewInstance(instanceEntities.InstanceProps{
		Id: "01TEST", Name: "pruebas", Image: "ubuntu:24.04", Address: "10.0.0.200",
		Port: 80, CPULimit: 2, MemLimit: "4GB", Created: "2026-12-30", Managed: true,
	})
}

// `croft create` printed [OK] and an address for a container that did not
// exist. The agent answers 200 before the first step and stops the work when
// the connection closes; the client took the 200 for the ending and closed it.
// Nothing is created unless whoever asked stays until the last step.
func TestCreatingStaysUntilTheLastStepHasRun(t *testing.T) {
	client, fake := agentOnASocket(t)

	if err := client.Create(context.Background(), aContainerToMake()); err != nil {
		t.Fatalf("creating failed: %v", err)
	}

	if !slices.Contains(fake.Commands, "lxc start pruebas") {
		t.Fatalf("create returned before the container was started; what ran:\n%s",
			strings.Join(fake.Commands, "\n"))
	}
}

// How a creation ended is the last line the agent sends, after a 200. A client
// that stops at the 200 says done whatever happened, and somebody goes on to
// work in a container that is not there.
func TestACreationThatFailedIsNotReportedAsDone(t *testing.T) {
	client, fake := agentOnASocket(t)
	fake.Failures["lxc init"] = errors.New("the image could not be downloaded")

	err := client.Create(context.Background(), aContainerToMake())

	if err == nil {
		t.Fatal("the first step failed and create said nothing")
	}
	if !strings.Contains(err.Error(), "the image could not be downloaded") {
		t.Fatalf("the reason was lost on the way back: %v", err)
	}
}

// The same client, the same mistake, on the way out: `croft destroy` said
// destroyed for a container still running and still holding its disk.
func TestADestructionThatFailedIsNotReportedAsDone(t *testing.T) {
	client, fake := agentOnASocket(t)
	fake.Failures["lxc delete"] = errors.New("the container is in use")

	err := client.Delete(context.Background(), "pruebas")

	if err == nil {
		t.Fatal("deleting failed and destroy said nothing")
	}
	if !strings.Contains(err.Error(), "the container is in use") {
		t.Fatalf("the reason was lost on the way back: %v", err)
	}
}
