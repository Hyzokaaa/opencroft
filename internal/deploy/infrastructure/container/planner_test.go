package container

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/Hyzokaaa/opencroft/internal/deploy/domain/entities"
	"github.com/Hyzokaaa/opencroft/internal/shared/plan"
)

func nodeService() *entities.Service {
	return entities.NewService(entities.ServiceProps{
		Name:     "backend",
		Source:   entities.Source{Repo: "https://github.com/user/app.git", Branch: "main"},
		Install:  []string{"npm ci"},
		Build:    []string{"npm run build"},
		Start:    "npm start",
		Runtime:  "node",
		Port:     3000,
		Packages: []string{"nodejs", "npm"},
	})
}

func planner() *Planner { return NewPlanner("lxc", "helpdesk", "10.0.0.200") }

func deploy(t *testing.T, service *entities.Service) plan.Plan {
	t.Helper()
	return planner().Deploy(Deployment{Service: service, At: time.Unix(0, 0)})
}

func text(p plan.Plan) string {
	lines := []string{}
	for _, step := range p.Steps {
		lines = append(lines, step.Shell())
	}
	return strings.Join(lines, "\n")
}

// A deployment that breaks the service is recoverable. One that breaks the
// database inside the container is not, unless there is a point to go back to.
func TestTheSnapshotIsTakenBeforeAnythingElse(t *testing.T) {
	steps := deploy(t, nodeService()).Steps

	if len(steps) == 0 {
		t.Fatal("empty plan")
	}
	if !strings.Contains(steps[0].Shell(), "snapshot") {
		t.Fatalf("the first step is %q", steps[0].Shell())
	}
}

// Turning snapshots off is a choice to deploy with no way back, made because a
// full copy of the container can freeze the host it runs on. A plan that took
// one anyway would bring back exactly what the choice was made to avoid; one
// that took none without being asked would lose the rollback silently.
func TestAServiceWithoutSnapshotsNeverTakesOne(t *testing.T) {
	without := Deployment{Service: nodeService(), At: time.Unix(0, 0), NoSnapshot: true}

	plans := map[string]plan.Plan{
		"deploying":               planner().Deploy(without),
		"looking at a repository": plan.New(planner().Checkout(without)...),
		"changing the environment": planner().ChangeEnvironment(
			nodeService(), "/srv/backend/.env", "PORT=1\n", 1, when(1), true),
	}
	for what, p := range plans {
		for _, step := range p.Steps {
			if len(step.Argv) > 1 && step.Argv[1] == "snapshot" {
				t.Errorf("%s takes a snapshot: %q", what, step.Shell())
			}
		}
	}

	if !strings.Contains(text(deploy(t, nodeService())), "lxc snapshot helpdesk") {
		t.Error("a service that never chose takes no snapshot either")
	}
}

// Old snapshots are still cleared when no new one is taken: turning snapshots
// off must not leave a dozen full copies of the container behind for ever.
func TestWithoutSnapshotsTheOldOnesAreStillCleared(t *testing.T) {
	existing := []string{}
	for i := 1; i <= 6; i++ {
		existing = append(existing, entities.SnapshotName("backend", when(i)))
	}
	removed := 0
	for _, step := range planner().Deploy(Deployment{
		Service: nodeService(), At: time.Unix(0, 0), Existing: existing, NoSnapshot: true,
	}).Steps {
		if len(step.Argv) > 2 && step.Argv[1] == "delete" {
			removed++
		}
	}
	if removed != len(existing)-Keep {
		t.Errorf("removes %d of %d", removed, len(existing))
	}
}

// Repairing is offered to somebody whose deployment just failed, and it
// deletes files. It must reach nothing but git's own empty ones, and do
// nothing a deployment would — no reset, no build, no restart — so that what
// runs is only ever changed by a plan that says it deploys.
func TestARepairOnlyTouchesGitsOwnFiles(t *testing.T) {
	for _, service := range []*entities.Service{nodeService(), adoptedSite()} {
		steps := planner().Repair(service).Steps
		if len(steps) != 2 {
			t.Fatalf("%s: %d steps", service.Name, len(steps))
		}
		if got := steps[0].Shell(); !strings.HasSuffix(got, "find "+service.Path+"/.git -type f -empty -delete") {
			t.Errorf("%s removes: %s", service.Name, got)
		}
		body := text(planner().Repair(service))
		for _, never := range []string{"reset", "build", "systemctl", "rm ", "snapshot"} {
			if strings.Contains(body, never) {
				t.Errorf("%s: a repair runs %q:\n%s", service.Name, never, body)
			}
		}
		if !strings.Contains(body, "fetch --refetch") || !strings.Contains(body, service.Source.Repo) {
			t.Errorf("%s: the branch is not fetched again from where it records:\n%s", service.Name, body)
		}
	}
}

// An adopted checkout is somebody else's and keeps its whole history; one croft
// cloned is shallow on purpose. A repair leaves each the way it found it.
func TestARepairKeepsTheCheckoutTheShapeItWas(t *testing.T) {
	if body := text(planner().Repair(nodeService())); !strings.Contains(body, "--depth 10") {
		t.Errorf("croft's own checkout comes back whole:\n%s", body)
	}
	site := text(planner().Repair(adoptedSite()))
	if strings.Contains(site, "--depth") || !strings.Contains(site, "safe.directory=") {
		t.Errorf("the adopted checkout is made shallow, or refused as someone else's:\n%s", site)
	}
}

// Every step either acts on the container from outside, or runs inside it, or
// is the readiness check — which has to be outside, and says so.
func TestTheCommandsGoWhereTheyShould(t *testing.T) {
	for _, step := range deploy(t, withHealth(nodeService())).Steps {
		switch step.Argv[0] {
		case "sh":
			if !strings.Contains(step.Describe, "answers") {
				t.Errorf("%q runs a shell on the host for no stated reason", step.Describe)
			}
		case "lxc":
			if step.Argv[1] == "exec" && step.Argv[2] != "helpdesk" {
				t.Errorf("%q runs in %q", step.Describe, step.Argv[2])
			}
		default:
			t.Errorf("%q starts with %q", step.Describe, step.Argv[0])
		}
	}
}

// One command that works whether or not the code is already there. Two plans,
// one for the first deployment and one for the rest, is two things to keep
// correct.
func TestFetchingWorksTheFirstTimeAndEveryTimeAfter(t *testing.T) {
	body := text(deploy(t, nodeService()))

	if !strings.Contains(body, "git clone") {
		t.Error("no first deployment")
	}
	if !strings.Contains(body, "reset --hard FETCH_HEAD") {
		t.Error("no way to update an existing checkout")
	}
}

// One commit is enough to deploy and not enough to go back. Going back to the
// previous commit is the rollback that leaves the rest of the container alone,
// so the history has to come down with it.
func TestEnoughHistoryComesDownToGoBack(t *testing.T) {
	if Depth < 2 {
		t.Fatalf("a depth of %d cannot reach a previous commit", Depth)
	}
	if !strings.Contains(text(deploy(t, nodeService())), "--depth 10") {
		t.Error("the checkout is shallower than the rollback needs")
	}
}

func TestAPinnedCommitIsWhatGetsCheckedOut(t *testing.T) {
	service := nodeService()
	service.Source.Commit = "abc1234"

	body := text(deploy(t, service))
	if !strings.Contains(body, "reset --hard abc1234") {
		t.Errorf("the pinned commit is not checked out:\n%s", body)
	}
}

func fetchStep(t *testing.T, service *entities.Service) plan.Step {
	t.Helper()
	for _, step := range deploy(t, service).Steps {
		if strings.HasPrefix(step.Describe, "Fetch") {
			return step
		}
	}
	t.Fatal("no fetch step")
	return plan.Step{}
}

// A service moved to another repository keeps its checkout, whose origin is
// still the old one. Fetching origin would deploy the old code under a plan
// that names the new.
func TestAnExistingCheckoutIsFetchedFromTheRecordedRepository(t *testing.T) {
	service := nodeService()
	service.Source.Repo = "https://gitlab.example.com/core/backend.git"
	step := fetchStep(t, service)
	body := step.Argv[len(step.Argv)-1]

	if strings.Contains(body, "origin main") || strings.Contains(body, "fetch --depth 10 origin") {
		t.Errorf("the checkout is fetched from origin: %s", body)
	}
	for _, wanted := range []string{
		"remote set-url origin https://gitlab.example.com/core/backend.git",
		"fetch --depth 10 https://gitlab.example.com/core/backend.git main",
		"reset --hard FETCH_HEAD",
		"git clone --depth 10 --branch main https://gitlab.example.com/core/backend.git",
	} {
		if !strings.Contains(body, wanted) {
			t.Errorf("the fetch lacks %q: %s", wanted, body)
		}
	}
	if !strings.Contains(step.Describe, "https://gitlab.example.com/core/backend.git") ||
		!strings.Contains(step.Describe, "origin") {
		t.Errorf("the step does not say what it does: %q", step.Describe)
	}
}

// Going back to a commit fetches from the same repository, and a commit that
// is not there is said in words a person can act on.
func TestAPinnedCommitComesFromTheRecordedRepository(t *testing.T) {
	service := nodeService()
	service.Source.Commit = "abc1234"
	step := fetchStep(t, service)
	body := step.Argv[len(step.Argv)-1]

	for _, wanted := range []string{
		"fetch --depth 10 https://github.com/user/app.git main",
		"reset --hard abc1234",
		"cat-file -e 'abc1234^{commit}'",
		"abc1234 is not among the last 10 commits of main at https://github.com/user/app.git",
	} {
		if !strings.Contains(body, wanted) {
			t.Errorf("the fetch lacks %q: %s", wanted, body)
		}
	}
}

// The URL is checked before it gets here, but the check lets through
// characters a shell acts on.
func TestARepositoryIsOneWordOfTheCommand(t *testing.T) {
	service := nodeService()
	service.Source.Repo = "https://example.com/a;reboot"
	step := fetchStep(t, service)
	body := step.Argv[len(step.Argv)-1]

	if strings.Contains(body, " https://example.com/a;reboot") {
		t.Errorf("the URL reaches the shell unquoted: %s", body)
	}
	if !strings.Contains(body, "'https://example.com/a;reboot'") {
		t.Errorf("the URL is not quoted: %s", body)
	}
}

// A server that leaves out the intermediates of its certificate works in a
// browser and fails in git. What it leaves out is trusted before anything is
// fetched, in a step that names it — and only when something is missing.
func TestWhatTheServerLeavesOutIsTrustedBeforeTheFetch(t *testing.T) {
	if strings.Contains(text(deploy(t, nodeService())), "update-ca-certificates") {
		t.Error("a server that sends its whole chain still gets certificates trusted")
	}

	steps := planner().Deploy(Deployment{Service: nodeService(), At: time.Unix(0, 0), Missing: &Missing{
		Host: "gitlab.example.com", Root: "ISRG Root X2",
		Certificates: []Certificate{{Name: "YE2", PEM: []byte("ye2")}, {Name: "Root YE", PEM: []byte("root")}},
	}}).Steps
	trusted, fetched := -1, -1
	for i, step := range steps {
		if strings.HasPrefix(step.Describe, "Trust") {
			trusted = i
		}
		if strings.HasPrefix(step.Describe, "Fetch") {
			fetched = i
		}
	}
	if trusted < 0 || fetched < 0 || trusted > fetched {
		t.Fatalf("trusted at %d, fetched at %d", trusted, fetched)
	}

	step := steps[trusted]
	for _, name := range []string{"YE2 and Root YE", "gitlab.example.com", "ISRG Root X2"} {
		if !strings.Contains(step.Describe, name) {
			t.Errorf("the step does not name %s: %q", name, step.Describe)
		}
	}
	command := step.Argv[len(step.Argv)-1]
	for _, wanted := range []string{TrustedDir + "/root-ye.crt", TrustedDir + "/ye2.crt", "update-ca-certificates"} {
		if !strings.Contains(command, wanted) {
			t.Errorf("the step lacks %q", wanted)
		}
	}
}

func TestTheStepsHappenInAnOrderThatCanWork(t *testing.T) {
	service := withEnv(withHealth(nodeService()))
	lines := strings.Split(text(deploy(t, service)), "\n")

	at := func(fragment string) int {
		for i, line := range lines {
			if strings.Contains(line, fragment) {
				return i
			}
		}
		return -1
	}

	// The environment file is written after the checkout: cloning into a
	// directory that already has files in it fails.
	order := []string{
		"snapshot", "apt-get install", "git clone", ".env",
		"npm ci", "npm run build", "systemctl enable", "curl -fsS",
	}
	previous := -1

	for _, fragment := range order {
		found := at(fragment)
		if found < 0 {
			t.Fatalf("%q never happens", fragment)
		}
		if found < previous {
			t.Errorf("%q happens too early", fragment)
		}
		previous = found
	}
}

// git fetches the code and curl is what asks whether it came up. Neither is
// optional, whatever the runtime needs.
func TestTheToolsTheDeploymentItselfNeedsAreAlwaysInstalled(t *testing.T) {
	service := nodeService()
	service.Packages = nil

	body := text(deploy(t, service))
	for _, tool := range []string{"git", "curl"} {
		if !strings.Contains(body, " "+tool) {
			t.Errorf("%s is not installed:\n%s", tool, body)
		}
	}
}

// systemd restarts the service, not us watching it.
func TestTheUnitRestartsOnItsOwn(t *testing.T) {
	body := text(deploy(t, nodeService()))

	if !strings.Contains(body, "Restart=on-failure") {
		t.Error("a crash would leave it down")
	}
	if !strings.Contains(body, "WantedBy=multi-user.target") {
		t.Error("it would not come back after a reboot")
	}
	if !strings.Contains(body, "EnvironmentFile=-") {
		t.Error("a missing environment file would stop it starting")
	}
}

// A container can run several services, so nothing about one may be named
// after the container. Two services sharing a unit would silently replace each
// other.
func TestEachServiceGetsItsOwnUnitAndPath(t *testing.T) {
	backend := nodeService()
	client := entities.NewService(entities.ServiceProps{
		Name:   "client",
		Source: entities.Source{Repo: "https://github.com/user/web.git"},
		Start:  "nginx -g 'daemon off;'",
	})

	if backend.Unit() == client.Unit() {
		t.Errorf("both are %q", backend.Unit())
	}
	if backend.Path == client.Path {
		t.Errorf("both live in %q", backend.Path)
	}
	if !strings.Contains(text(deploy(t, backend)), "croft-backend") {
		t.Error("the unit is not named after the service")
	}
}

func TestTheEnvironmentIsWrittenBesideTheCodeAndKeptPrivate(t *testing.T) {
	var write plan.Step
	for _, step := range deploy(t, withEnv(nodeService())).Steps {
		if strings.Contains(step.Shell(), "base64 -d > /srv/backend/.env") {
			write = step
		}
	}
	if write.Describe == "" {
		t.Fatal("the environment file is not written beside the code")
	}

	encoded := strings.SplitN(strings.SplitN(write.Shell(), "printf %s '", 2)[1], "'", 2)[0]
	decoded, _ := base64.StdEncoding.DecodeString(encoded)
	if !strings.Contains(string(decoded), "JWT_SECRET=s3cret") {
		t.Errorf("the variables are not written: %q", decoded)
	}
	if !strings.Contains(write.Shell(), "umask 077") {
		t.Error("a new file holding the secrets would be readable by others")
	}
	if !write.Secret {
		t.Error("the step carrying the secrets would be written into the history")
	}
}

// Whatever the file holds is written back byte for byte, however it looks — a
// line that reads like the end of a heredoc included. In a heredoc, that line
// would end the file and run the rest as root.
func TestNothingInTheFileCanEndItEarly(t *testing.T) {
	hostile := "PORT=3000\nCROFT_ENV\nEOF\n'; rm -rf / #\n"
	step := planner().WriteEnvironment(nodeService(), "/srv/backend/.env", hostile, 1)

	encoded := strings.SplitN(strings.SplitN(step.Shell(), "printf %s '", 2)[1], "'", 2)[0]
	decoded, _ := base64.StdEncoding.DecodeString(encoded)
	if string(decoded) != hostile {
		t.Errorf("written as %q", decoded)
	}
	if strings.Contains(step.Shell(), "rm -rf") {
		t.Errorf("the content reaches the shell as it is:\n%s", step.Shell())
	}
}

// The file is shown in the plan before it is written, so it must not churn
// between two identical deployments.
func TestTheEnvironmentFileIsStable(t *testing.T) {
	first := withEnv(nodeService()).EnvContent()

	for i := 0; i < 20; i++ {
		if again := withEnv(nodeService()).EnvContent(); again != first {
			t.Fatalf("the file changed between renderings:\n%q\n%q", first, again)
		}
	}
}

func TestNoEnvironmentMeansNoStepAtAll(t *testing.T) {
	if strings.Contains(text(deploy(t, nodeService())), "base64 -d > /srv/backend/.env") {
		t.Error("an empty environment file would be written for no reason")
	}
}

// A changed environment takes effect the way that service reads it: a process
// at start, a site's build when it is built.
func TestAChangedEnvironmentTakesEffect(t *testing.T) {
	process := text(planner().ChangeEnvironment(nodeService(), "/srv/backend/.env", "PORT=1\n", 1, when(1), false))
	if !strings.Contains(process, "systemctl restart croft-backend") {
		t.Errorf("the process is never restarted:\n%s", process)
	}

	site := text(planner().ChangeEnvironment(adoptedSite(), "/opt/open-helpdesk/client/.env", "VITE_X=1\n", 1, when(1), false))
	if strings.Contains(site, "systemctl") || !strings.Contains(site, "npm run build") ||
		!strings.Contains(site, "/var/www/openhelpdesk.croft-new") {
		t.Errorf("the site is not rebuilt and published:\n%s", site)
	}
	if !strings.Contains(site, "snapshot") {
		t.Error("no way back from a variable deleted by mistake")
	}
}

// Nothing reports readiness, so it is asked repeatedly — from the host,
// because that is where nginx will ask from. A service bound to 127.0.0.1
// inside the container passes an inside check and serves nobody.
func TestReadinessIsAskedFromOutsideTheContainer(t *testing.T) {
	body := text(deploy(t, withHealth(nodeService())))

	if !strings.Contains(body, "http://10.0.0.200:3000/health") {
		t.Errorf("the check does not go through the container's address:\n%s", body)
	}
	if !strings.Contains(body, "is-active") {
		t.Error("a unit that died would be waited for anyway")
	}
	if !strings.Contains(body, "exit 1") {
		t.Error("a deployment that never answers would be called a success")
	}
}

func TestABodyConditionOnlyAppearsWhenAsked(t *testing.T) {
	service := withHealth(nodeService())
	service.Health.Contains = "ok"

	if !strings.Contains(text(deploy(t, service)), "*ok*") {
		t.Error("the body condition is missing")
	}
}

// Without somewhere to ask, the deployment finishes when the unit is up, which
// is a weaker promise — but not a false one.
func TestNoHealthPathMeansNoWaiting(t *testing.T) {
	if strings.Contains(text(deploy(t, nodeService())), "curl -fsS") {
		t.Error("something is being waited for that was never configured")
	}
}

// The readiness check is what lets the panel say a deployment worked rather
// than finished. Marking any other step would claim it for a service nobody
// asked.
func TestOnlyTheReadinessCheckProvesADeployment(t *testing.T) {
	proving := 0
	for _, step := range deploy(t, withHealth(nodeService())).Steps {
		if step.Proves {
			proving++
			if !strings.Contains(step.Shell(), "/health") {
				t.Errorf("a step that is not the check proves the deployment: %s", step.Describe)
			}
		}
	}
	if proving != 1 {
		t.Errorf("%d steps prove the deployment, want the one check", proving)
	}
	for _, step := range deploy(t, nodeService()).Steps {
		if step.Proves {
			t.Errorf("with no check configured, %q claims to prove it", step.Describe)
		}
	}
}

// Pruning is the one place croft removes something on its own, so it happens
// in the open, one step at a time.
func TestPruningOnlyTouchesOurOwnSnapshots(t *testing.T) {
	existing := []string{
		"before-upgrade",
		entities.SnapshotName("backend", when(1)),
		entities.SnapshotName("backend", when(2)),
		entities.SnapshotName("backend", when(3)),
		entities.SnapshotName("backend", when(4)),
		entities.SnapshotName("client", when(1)),
	}

	p := planner().Deploy(Deployment{
		Service: nodeService(), At: time.Unix(0, 0), Existing: existing,
	})

	removed := []string{}
	for _, step := range p.Steps {
		if len(step.Argv) > 1 && step.Argv[1] == "delete" {
			removed = append(removed, step.Argv[2])
		}
	}

	if len(removed) == 0 {
		t.Fatal("nothing was pruned, so snapshots accumulate forever")
	}
	for _, snapshot := range removed {
		if strings.Contains(snapshot, "before-upgrade") {
			t.Errorf("would remove %q, which we did not take", snapshot)
		}
		if strings.Contains(snapshot, "client") {
			t.Errorf("would remove %q, which belongs to another service", snapshot)
		}
	}
}

// Snapshots that pile up are a whole copy of the container each. However
// often a deployment fails, what is left is the last few, the known good one,
// and the one it took — and the newest are never the ones removed.
func TestFailedDeploymentsDoNotPileUpSnapshots(t *testing.T) {
	existing := []string{}
	for i := 1; i <= 6; i++ {
		existing = append(existing, entities.SnapshotName("backend", when(i)))
	}
	healthy := existing[0]

	steps := planner().Deploy(Deployment{
		Service: withHealth(nodeService()), At: time.Unix(0, 0), Existing: existing, Healthy: healthy,
	}).Steps

	removed, taken := map[string]bool{}, -1
	for i, step := range steps {
		if len(step.Argv) > 2 && step.Argv[1] == "delete" {
			if taken >= 0 {
				t.Errorf("step %d removes a snapshot after the new one was taken", i+1)
			}
			removed[strings.TrimPrefix(step.Argv[2], "helpdesk/")] = true
		}
		if len(step.Argv) > 1 && step.Argv[1] == "snapshot" {
			taken = i
		}
	}

	if len(existing)-len(removed) != Keep+1 {
		t.Errorf("%d of %d are removed, leaving more than the last %d and the known good one",
			len(removed), len(existing), Keep)
	}
	if removed[healthy] {
		t.Error("the known good snapshot is removed")
	}
	for _, newest := range existing[len(existing)-Keep:] {
		if removed[newest] {
			t.Errorf("%s, one of the newest, is removed", newest)
		}
	}
}

// Looking at a repository takes a snapshot too, and clears the same way.
func TestLookingAtARepositoryDoesNotPileUpSnapshots(t *testing.T) {
	existing := []string{}
	for i := 1; i <= 6; i++ {
		existing = append(existing, entities.SnapshotName("backend", when(i)))
	}
	removed := 0
	for _, step := range planner().Checkout(Deployment{Service: nodeService(), At: time.Unix(0, 0), Existing: existing}) {
		if len(step.Argv) > 2 && step.Argv[1] == "delete" {
			removed++
		}
	}
	if removed != len(existing)-Keep {
		t.Errorf("looking removes %d of %d", removed, len(existing))
	}
}

func withHealth(service *entities.Service) *entities.Service {
	service.Health = entities.Health{Path: "/health"}
	return service
}

func withEnv(service *entities.Service) *entities.Service {
	service.Env = map[string]string{"JWT_SECRET": "s3cret", "DB_HOST": "postgres", "PORT": "3000"}
	return service
}

func when(hour int) time.Time {
	return time.Date(2026, 9, 11, hour, 0, 0, 0, time.UTC)
}

// A command that never returns — a server typed into the wrong box — would
// otherwise hold the deployment until something far away gave up, with nothing
// said. The limit runs inside the container, so it kills the process too
// rather than leaving it orphaned.
func TestTheStepsThatMustFinishAreGivenALimit(t *testing.T) {
	for _, step := range deploy(t, nodeService()).Steps {
		mustFinish := step.Describe == "Install dependencies" || step.Describe == "Build"

		bounded := len(step.Argv) > 3 && step.Argv[3] == "--" && step.Argv[4] == "timeout"
		if mustFinish && !bounded {
			t.Errorf("%q could run for ever: %v", step.Describe, step.Argv)
		}
		if !mustFinish && bounded {
			t.Errorf("%q is limited and should not be: %v", step.Describe, step.Argv)
		}
	}
}

// The one that keeps running is the unit, and systemd is what watches it.
// A limit there would stop the service itself.
func TestTheServiceItselfIsNotLimited(t *testing.T) {
	if strings.Contains(text(deploy(t, nodeService())), "timeout 900 sh -lc systemctl") {
		t.Error("starting the service is on a clock")
	}
}

// Everything a removal does below the snapshot is irreversible, so the
// snapshot has to come first — and it must not be a deploy snapshot, because
// pruning would eventually take away the only way back to something somebody
// chose to delete.
func TestRemovingAServiceKeepsAWayBackForever(t *testing.T) {
	service := nodeService()
	steps := planner().Destroy(service, []string{"user.croft.service.backend.repo"}, nil, when(1)).Steps

	if len(steps) == 0 || !strings.Contains(steps[0].Shell(), "snapshot") {
		t.Fatalf("the first step is %v", steps)
	}

	taken := steps[0].Argv[len(steps[0].Argv)-1]
	if !entities.Ours(taken) {
		t.Errorf("%s would not be recognised as ours", taken)
	}
	if entities.OfService(taken, service.Name) {
		t.Errorf("%s is prunable, so the only way back would age out", taken)
	}
}

// The environment file lives beside the code, so removing the checkout takes
// the secrets with it. That is correct, and it is why the plan has to say so.
func TestRemovingAServiceSaysItTakesTheEnvironmentWithIt(t *testing.T) {
	service := nodeService()
	p := planner().Destroy(service, nil, nil, when(1))

	if !strings.Contains(text(p), "rm -rf /srv/backend") {
		t.Errorf("the checkout is left behind:\n%s", text(p))
	}

	said := false
	for _, step := range p.Steps {
		if strings.Contains(step.Describe, ".env") {
			said = true
		}
	}
	if !said {
		t.Error("nothing warns that the environment file goes too")
	}
}

// A failure halfway should leave a service the panel still knows about, which
// can be looked at and tried again — not a directory nobody remembers owning.
func TestWhatCroftRecordedIsForgottenLast(t *testing.T) {
	keys := []string{"user.croft.service.backend.repo", "user.croft.service.backend.start"}
	steps := planner().Destroy(nodeService(), keys, nil, when(1)).Steps

	removal, forgetting := -1, -1
	for i, step := range steps {
		if strings.Contains(step.Shell(), "rm -rf") {
			removal = i
		}
		if strings.Contains(step.Shell(), "config unset") && forgetting < 0 {
			forgetting = i
		}
	}

	if removal < 0 || forgetting < 0 || forgetting < removal {
		t.Errorf("forgetting happens at %d and removal at %d", forgetting, removal)
	}
}

// The index has to agree with what is on the container, so what is left is
// written rather than the removed one being subtracted somewhere else.
func TestTheIndexIsLeftSayingWhatRemains(t *testing.T) {
	body := text(planner().Destroy(nodeService(), nil, []string{"client"}, when(1)))

	if !strings.Contains(body, "config set helpdesk "+entities.IndexKey+" client") {
		t.Errorf("the index would not match the container:\n%s", body)
	}
}

func adoptedService() *entities.Service {
	service := nodeService()
	service.Path = "/opt/open-helpdesk/backend"
	service.Source.Branch = "dev"
	service.Start = ""
	service.Adopted = &entities.Adoption{
		Unit: "openhelpdesk-backend", RunAs: "openhelpdesk", EnvFile: "/opt/open-helpdesk/backend/.env",
	}
	return service
}

// Adopting is a bargain: croft takes over the code and leaves the unit and the
// environment file as whoever wrote them left them. A redeploy that rewrote
// either would break it — a unit written by hand carries User=, After= and
// whatever else its author needed.
func TestAnAdoptedServiceKeepsItsOwnUnitAndEnvironment(t *testing.T) {
	service := adoptedService()
	service.Env = map[string]string{"JWT_SECRET": "would-overwrite-theirs"}
	body := text(deploy(t, service))

	for _, forbidden := range []string{"/etc/systemd/system/", "CROFT_ENV", "croft-backend", "enable --now"} {
		if strings.Contains(body, forbidden) {
			t.Errorf("the plan touches %q:\n%s", forbidden, body)
		}
	}
	if !strings.Contains(body, "systemctl restart openhelpdesk-backend") {
		t.Errorf("its own unit is never restarted:\n%s", body)
	}
}

// The build runs as root, so the files it writes are root's. The unit runs as
// its own user, which is who the checkout is given back to — before the
// restart, so the process never starts against files it cannot own.
func TestAnAdoptedCheckoutIsGivenBackBeforeItRestarts(t *testing.T) {
	steps := deploy(t, adoptedService()).Steps

	given, restarted := -1, -1
	for i, step := range steps {
		if strings.Contains(step.Shell(), "chown -R openhelpdesk: /opt/open-helpdesk/backend") {
			given = i
		}
		if strings.Contains(step.Shell(), "systemctl restart") {
			restarted = i
		}
	}
	if given < 0 || restarted < 0 || given > restarted {
		t.Errorf("given back at %d, restarted at %d", given, restarted)
	}
}

func TestNothingIsGivenBackToRoot(t *testing.T) {
	for _, user := range []string{"", "root"} {
		service := adoptedService()
		service.Adopted.RunAs = user
		if body := text(deploy(t, service)); strings.Contains(body, "chown") {
			t.Errorf("RunAs %q still chowns:\n%s", user, body)
		}
	}
}

// The checkout was there before croft and belongs to someone else: it is
// fetched as it is — never cloned over, never turned shallow — from the
// repository croft recorded, with git told for this one command that the
// owner is expected.
func TestAnAdoptedCheckoutIsFetchedAsItIs(t *testing.T) {
	var fetch string
	for _, step := range deploy(t, adoptedService()).Steps {
		if strings.HasPrefix(step.Describe, "Fetch") {
			fetch = step.Shell()
		}
	}

	for _, forbidden := range []string{"clone", "--depth"} {
		if strings.Contains(fetch, forbidden) {
			t.Errorf("the fetch uses %q: %s", forbidden, fetch)
		}
	}
	for _, wanted := range []string{
		"safe.directory=/opt/open-helpdesk/backend",
		"remote set-url origin https://github.com/user/app.git",
		"fetch --tags --force https://github.com/user/app.git dev",
		"reset --hard FETCH_HEAD",
	} {
		if !strings.Contains(fetch, wanted) {
			t.Errorf("the fetch lacks %q: %s", wanted, fetch)
		}
	}
}

// Taking something on changes nothing inside the container. The first change
// is the next deployment, which has its own plan and its own snapshot.
// A fetch from a URL brings the branch and nothing else. An adopted checkout
// that names its builds after its latest release tag would go on naming them
// after the one it had when it was adopted (dev.openhelpdesk.dev called
// 1.44.0 work 1.23.0, its newest tag being months old).
func TestAnAdoptedCheckoutKeepsUpWithTheTagsOfItsRepository(t *testing.T) {
	var step plan.Step
	for _, s := range deploy(t, adoptedService()).Steps {
		if strings.HasPrefix(s.Describe, "Fetch") {
			step = s
		}
	}
	fetch := step.Shell()

	if !strings.Contains(fetch, "fetch --tags --force https://github.com/user/app.git dev") {
		t.Errorf("the tags are not fetched: %s", fetch)
	}
	// The branch is still what FETCH_HEAD names first: the tags come marked
	// not-for-merge, so the reset lands on the branch
	if !strings.Contains(fetch, "reset --hard FETCH_HEAD") {
		t.Errorf("the checkout is not reset to the branch: %s", fetch)
	}
	if !strings.Contains(step.Describe, "tags") {
		t.Errorf("the step does not say it fetches the tags: %q", step.Describe)
	}
}

func TestAdoptingOnlyWritesDownWhatWasFound(t *testing.T) {
	steps := planner().Adopt(adoptedService(), []string{"backend"}).Steps

	for _, step := range steps {
		if step.Argv[1] != "config" || step.Argv[2] != "set" {
			t.Errorf("adopting would run %s", step.Shell())
		}
	}

	body := text(plan.New(steps...))
	for _, wanted := range []string{
		"user.croft.service.backend.adopted-unit openhelpdesk-backend",
		"user.croft.service.backend.run-as openhelpdesk",
		"user.croft.service.backend.branch dev",
		entities.IndexKey + " backend",
	} {
		if !strings.Contains(body, wanted) {
			t.Errorf("never records %q:\n%s", wanted, body)
		}
	}
}

// Letting go of something croft did not create must not take it away. Only
// croft's notes are forgotten.
func TestReleasingTouchesNothingButWhatCroftRecorded(t *testing.T) {
	keys := []string{"user.croft.service.backend.repo", "user.croft.service.backend.adopted-unit"}
	for _, step := range planner().Release(keys, nil).Steps {
		if step.Argv[1] != "config" {
			t.Errorf("releasing would run %s", step.Shell())
		}
	}
}

func adoptedSite() *entities.Service {
	service := nodeService()
	service.Path = "/opt/open-helpdesk/client"
	service.Start, service.Port = "", 0
	service.Adopted = &entities.Adoption{Site: "/var/www/openhelpdesk", Output: "dist", RunAs: "root"}
	return service
}

// A site is published whole or not at all: a build with nothing to serve is
// refused before anything is touched, and the new files replace the old ones
// by rename rather than by copying over them while they are being served.
func TestASiteIsPublishedWholeOrNotAtAll(t *testing.T) {
	var publish string
	for _, step := range deploy(t, adoptedSite()).Steps {
		if strings.HasPrefix(step.Describe, "Publish") {
			publish = step.Shell()
		}
	}
	if publish == "" {
		t.Fatal("nothing publishes the site")
	}

	order := []string{
		"test -f /opt/open-helpdesk/client/dist/index.html",
		"cp -r /opt/open-helpdesk/client/dist /var/www/openhelpdesk.croft-new",
		"--reference=/var/www/openhelpdesk",
		"mv /var/www/openhelpdesk /var/www/openhelpdesk.croft-old",
		"mv /var/www/openhelpdesk.croft-new /var/www/openhelpdesk",
	}
	at := -1
	for _, fragment := range order {
		next := strings.Index(publish, fragment)
		if next <= at {
			t.Fatalf("%q is missing or out of order in:\n%s", fragment, publish)
		}
		at = next
	}
}

// A site has no process: nothing to restart, no unit to write, and no
// readiness to wait for even if one was asked.
func TestASiteDeploymentTouchesNoUnit(t *testing.T) {
	site := withHealth(adoptedSite())
	if body := text(deploy(t, site)); strings.Contains(body, "systemctl") {
		t.Errorf("a site deployment touches a unit:\n%s", body)
	}
}
