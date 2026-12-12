package cli

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/geodro/lerd/internal/config"
	gitpkg "github.com/geodro/lerd/internal/git"
	"github.com/geodro/lerd/internal/linker"
	"github.com/geodro/lerd/internal/webserver"
)

// An instance change on a paused site keeps it and its worktrees on the paused
// page, which now lists the instances, instead of serving the app again.
func TestApplyInstanceChange_keepsAPausedSitePaused(t *testing.T) {
	var steps []string
	prevChange, prevSite, prevWts, prevWt, prevHosts, prevReload := instanceDomainChangeFn, applyPausedSiteFn, unmovedWorktreesFn, unmovedPausedWorktreeFn, instanceHostsFn, instanceReloadFn
	t.Cleanup(func() {
		instanceDomainChangeFn, applyPausedSiteFn, unmovedWorktreesFn, unmovedPausedWorktreeFn, instanceHostsFn, instanceReloadFn = prevChange, prevSite, prevWts, prevWt, prevHosts, prevReload
	})
	instanceDomainChangeFn = func(*config.Site, string) ([]error, error) { steps = append(steps, "live"); return nil, nil }
	applyPausedSiteFn = func(config.Site) error { steps = append(steps, "paused site"); return nil }
	unmovedWorktreesFn = func(string, string) ([]gitpkg.Worktree, error) {
		return []gitpkg.Worktree{{Branch: "feat", Domain: "feat.acme.test"}}, nil
	}
	unmovedPausedWorktreeFn = func(domain, _, _ string, _ bool) error { steps = append(steps, "paused "+domain); return nil }
	instanceHostsFn = func() error { steps = append(steps, "hosts"); return nil }
	instanceReloadFn = func() error { steps = append(steps, "reload"); return nil }

	site := config.Site{Name: "acme", Path: t.TempDir(), Domains: []string{"acme.test"}, Paused: true}
	if err := applyInstanceChange(&site); err != nil {
		t.Fatal(err)
	}
	if want := []string{"paused site", "paused feat.acme.test", "hosts", "reload"}; !slices.Equal(steps, want) {
		t.Errorf("steps = %v, want %v", steps, want)
	}
}

// lerd instance add makes the instance's database and runs its default-on
// per_instance setup before it serves the domain once and starts the workers; a
// failed setup stops it there, and with no step to run it is served at once.
func TestRunInstanceAdd_setsUpBeforeServingAndWorkers(t *testing.T) {
	for _, c := range []struct {
		name     string
		setupErr error
		migrate  bool
		want     []string
	}{
		{"setup passes", nil, true, []string{"adopted acme ap", "db mysql/acme_ap", "setup ap", "apply", "worker ap queue"}},
		{"setup fails", errors.New("migrate failed"), true, []string{"adopted acme ap", "db mysql/acme_ap", "setup ap"}},
		{"no setup step", nil, false, []string{"adopted acme ap", "db mysql/acme_ap", "apply", "worker ap queue"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			site := isolateInstanceSite(t)
			t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
			if c.migrate {
				withInstanceSetup(t, "migrate")
			}
			def := filepath.Join(config.StoreFrameworksDir(), "acme.yaml")
			body, _ := os.ReadFile(def)
			if err := os.WriteFile(def, append(body, "workers:\n  queue:\n    command: php artisan queue:work\n"...), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(site.Path, ".lerd.yaml"), []byte("framework: acme\nworkers: [queue]\ninstances:\n  eu: {}\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			t.Chdir(site.Path)
			var steps []string
			prevRun, prevDB, prevExec, prevApply, prevWorker, prevAdopt := ensureServiceRunning, createDatabase, setupExecFn, applyInstanceChangeFn, startInstanceWorkerFn, instancesAppliedFn
			t.Cleanup(func() {
				ensureServiceRunning, createDatabase, setupExecFn, applyInstanceChangeFn, startInstanceWorkerFn, instancesAppliedFn = prevRun, prevDB, prevExec, prevApply, prevWorker, prevAdopt
			})
			instancesAppliedFn = func(site, inst string) { steps = append(steps, "adopted "+site+" "+inst) }
			ensureServiceRunning = func(string) error { return nil }
			createDatabase = func(svc, name string) (bool, error) { steps = append(steps, "db "+svc+"/"+name); return true, nil }
			setupExecFn = func(_, _ string, env ...string) error {
				steps = append(steps, "setup "+strings.TrimPrefix(env[len(env)-1], "LERD_INSTANCE="))
				return c.setupErr
			}
			applyInstanceChangeFn = func(*config.Site) error { steps = append(steps, "apply"); return nil }
			startInstanceWorkerFn = func(_, _, inst, _, worker string, _ config.FrameworkWorker, _ bool) error {
				steps = append(steps, "worker "+inst+" "+worker)
				return nil
			}

			err := runInstanceAdd("ap", config.InstanceConfig{})
			if (err != nil) != (c.setupErr != nil) {
				t.Fatalf("err = %v, want an error only when setup fails", err)
			}
			if !slices.Equal(steps, c.want) {
				t.Errorf("steps = %v, want %v", steps, c.want)
			}
		})
	}
}

// A new instance runs the definition's default per_instance steps as itself and
// nothing else: not the seed, which is off by default, nor a checkout's step.
func TestRunInstanceSetup_runsTheNewInstancesDefaultSteps(t *testing.T) {
	site := isolateInstanceSite(t)
	def := filepath.Join(config.StoreFrameworksDir(), "acme.yaml")
	body, _ := os.ReadFile(def)
	steps := "setup:\n" +
		"  - {label: link, command: php artisan storage:link, default: true}\n" +
		"  - {label: migrate, command: php artisan migrate, default: true, per_instance: true}\n" +
		"  - {label: seed, command: php artisan db:seed, per_instance: true}\n"
	if err := os.WriteFile(def, append(body, steps...), 0o644); err != nil {
		t.Fatal(err)
	}
	var ran []string
	prev := setupExecFn
	t.Cleanup(func() { setupExecFn = prev })
	setupExecFn = func(_, command string, env ...string) error {
		ran = append(ran, strings.Join(append([]string{command}, env...), " "))
		return nil
	}
	if err := runInstanceSetup(&site, "eu"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"php artisan migrate LERD_SITE=acme LERD_INSTANCE=eu"}; !slices.Equal(ran, want) {
		t.Errorf("ran %q, want %q", ran, want)
	}
}

// lerd setup runs a per_instance step once per instance with its LERD_INSTANCE,
// and not on the checkout; any other step runs once on the checkout with none.
func TestPlanSetupSteps_perInstanceRunsAsEachInstanceNotTheCheckout(t *testing.T) {
	site := isolateInstanceSite(t)
	def := filepath.Join(config.StoreFrameworksDir(), "acme.yaml")
	body, _ := os.ReadFile(def)
	setup := "setup:\n  - {label: link, command: php artisan storage:link, default: true}\n  - {label: migrate, command: php artisan migrate, default: true, per_instance: true}\n"
	if err := os.WriteFile(def, append(body, setup...), 0o644); err != nil {
		t.Fatal(err)
	}
	var ran []string
	prev := setupExecFn
	t.Cleanup(func() { setupExecFn = prev })
	setupExecFn = func(dir, command string, env ...string) error {
		ran = append(ran, strings.Join(append([]string{command}, env...), " "))
		return nil
	}
	steps := planSetupSteps(site.Path, true)
	for _, label := range []string{"link", "migrate"} {
		i := slices.IndexFunc(steps, func(s setupStep) bool { return s.label == label })
		if i < 0 {
			t.Fatalf("lerd setup planned no %s step", label)
		}
		if err := steps[i].run(); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"php artisan storage:link", "php artisan migrate LERD_SITE=acme LERD_INSTANCE=eu", "php artisan migrate LERD_SITE=acme LERD_INSTANCE=us"}
	if !slices.Equal(ran, want) {
		t.Errorf("ran %q, want %q", ran, want)
	}
}

// linkedSite registers the site lerd would link at dir and writes its vhosts.
func linkedSite(t *testing.T, dir string) config.Site {
	t.Helper()
	cfg, err := config.LoadGlobal()
	if err != nil {
		t.Fatal(err)
	}
	plan, err := linker.Resolve(dir, cfg, linker.CLIPolicy("", false, nil))
	if err != nil {
		t.Fatal(err)
	}
	if err := config.AddSite(plan.Site); err != nil {
		t.Fatal(err)
	}
	if err := webserver.ApplySite(plan.Site); err != nil {
		t.Fatal(err)
	}
	return plan.Site
}

// An instance that a failed lerd instance add declared but never served leaves
// the registration as it was, yet lerd setup must still link to serve it.
func TestSettledRegistration_anUnservedInstanceIsNotSettled(t *testing.T) {
	site := linkedSite(t, isolateInstanceSite(t).Path)
	if _, settled := settledRegistration(site.Path); !settled {
		t.Fatal("a served site with its instances should be settled")
	}
	if err := os.Remove(filepath.Join(config.NginxConfD(), site.PrimaryDomain()+".instance-us.conf")); err != nil {
		t.Fatal(err)
	}
	if _, settled := settledRegistration(site.Path); settled {
		t.Error("an instance with no vhost reads as settled, so lerd setup would not serve it")
	}
	if err := webserver.ApplySite(site); err != nil {
		t.Fatal(err)
	}
	if _, settled := settledRegistration(site.Path); !settled {
		t.Error("serving the instance again should settle the site")
	}
}

// A site without instances is settled as before, whatever else its vhost says.
func TestSettledRegistration_otherVhostDriftStaysSettled(t *testing.T) {
	dir := isolateInstanceSite(t).Path
	if err := os.WriteFile(filepath.Join(dir, ".lerd.yaml"), []byte("framework: acme\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	site := linkedSite(t, dir)
	vhost := filepath.Join(config.NginxConfD(), site.PrimaryDomain()+".conf")
	body, err := os.ReadFile(vhost)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(vhost, append(body, "# edited by hand\n"...), 0o644); err != nil {
		t.Fatal(err)
	}
	if d, err := webserver.Drift(site); err != nil || !d.Drifted {
		t.Fatalf("the edited vhost should read as drifted: %+v %v", d, err)
	}
	if _, settled := settledRegistration(dir); !settled {
		t.Error("a drifted vhost on a site without instances made lerd setup link")
	}
}

// withInstanceSetup adds per_instance setup steps, on by default, to the acme definition.
func withInstanceSetup(t *testing.T, labels ...string) {
	t.Helper()
	def := filepath.Join(config.StoreFrameworksDir(), "acme.yaml")
	body, _ := os.ReadFile(def)
	body = append(body, "setup:\n"...)
	for _, l := range labels {
		body = append(body, "  - {label: "+l+", command: php artisan "+l+", default: true, per_instance: true}\n"...)
	}
	if err := os.WriteFile(def, body, 0o644); err != nil {
		t.Fatal(err)
	}
}

// pendingInstances is the site's instances the registry records as pending.
func pendingInstances(t *testing.T, site string) []string {
	t.Helper()
	s, err := config.FindSite(site)
	if err != nil {
		t.Fatal(err)
	}
	return s.PendingInstances
}

// An instance whose add failed stays unserved when adding or removing another
// rewrites the site's vhosts, as every vhost writer reads the record.
func TestAddInstance_anotherAddOrRemoveLeavesAFailedOneUnserved(t *testing.T) {
	site := linkedSite(t, isolateInstanceSite(t).Path)
	withInstanceSetup(t, "migrate")
	t.Chdir(site.Path)
	prevRun, prevDB, prevExec, prevApply, prevWorker, prevAdopt := ensureServiceRunning, createDatabase, setupExecFn, applyInstanceChangeFn, startInstanceWorkerFn, instancesAppliedFn
	t.Cleanup(func() {
		ensureServiceRunning, createDatabase, setupExecFn, applyInstanceChangeFn, startInstanceWorkerFn, instancesAppliedFn = prevRun, prevDB, prevExec, prevApply, prevWorker, prevAdopt
	})
	ensureServiceRunning = func(string) error { return nil }
	createDatabase = func(string, string) (bool, error) { return true, nil }
	instancesAppliedFn = func(string, string) {}
	startInstanceWorkerFn = func(string, string, string, string, string, config.FrameworkWorker, bool) error { return nil }
	setupExecFn = func(_, _ string, env ...string) error {
		if slices.Contains(env, "LERD_INSTANCE=ap") {
			return errors.New("migrate failed")
		}
		return nil
	}
	applyInstanceChangeFn = func(s *config.Site) error { return webserver.ApplySite(*s) }
	vhost := func(inst string) string {
		return filepath.Join(config.NginxConfD(), site.PrimaryDomain()+".instance-"+inst+".conf")
	}

	if err := runInstanceAdd("ap", config.InstanceConfig{}); err == nil {
		t.Fatal("ap's add should fail on its migrate")
	}
	if err := runInstanceAdd("bp", config.InstanceConfig{}); err != nil {
		t.Fatal(err)
	}
	if err := runInstanceRemove("eu"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(vhost("bp")); err != nil {
		t.Errorf("bp passed its setup, yet has no vhost: %v", err)
	}
	if _, err := os.Stat(vhost("ap")); !os.IsNotExist(err) {
		t.Errorf("ap failed its setup, yet another add and a remove served it (stat err %v)", err)
	}
	if got := pendingInstances(t, "acme"); !slices.Equal(got, []string{"ap"}) {
		t.Errorf("pending = %v, want ap alone", got)
	}
}

// One lerd setup pass serves a pending instance once it passed every step a new
// instance needs, whatever the mark was made for; one that failed seed stays.
func TestRunSetupStep_servesAnInstanceOnlyOnceEveryStepPassed(t *testing.T) {
	site := isolateInstanceSite(t)
	withInstanceSetup(t, "migrate", "seed")
	for _, inst := range []string{"eu", "us"} {
		if err := config.MarkInstancePending("acme", inst); err != nil {
			t.Fatal(err)
		}
	}
	served := 0
	prevExec, prevApply := setupExecFn, applyInstanceChangeFn
	t.Cleanup(func() { setupExecFn, applyInstanceChangeFn = prevExec, prevApply })
	setupExecFn = func(_, command string, env ...string) error {
		if command == "php artisan seed" && slices.Contains(env, "LERD_INSTANCE=eu") {
			return errors.New("seed failed")
		}
		return nil
	}
	applyInstanceChangeFn = func(*config.Site) error { served++; return nil }

	steps := site.NewInstanceSetup()
	pass := startPass(t, &site, steps)
	if err := runSetupStep(&site, pass, site.Path, steps[0]); err != nil {
		t.Fatal(err)
	}
	if served != 0 {
		t.Errorf("served after migrate alone, %d times", served)
	}
	if err := runSetupStep(&site, pass, site.Path, steps[1]); err == nil {
		t.Error("eu's seed failure was not reported")
	}
	if got := pendingInstances(t, "acme"); !slices.Equal(got, []string{"eu"}) {
		t.Errorf("pending = %v, want eu alone", got)
	}
	if served != 1 {
		t.Errorf("us passed both steps and was served %d times, want once", served)
	}
	// A later pass that offers both but runs seed alone has not run migrate, so eu stays pending.
	if err := runSetupStep(&site, startPass(t, &site, steps), site.Path, steps[1]); err == nil {
		t.Error("eu's seed failure was not reported")
	}
	setupExecFn = func(string, string, ...string) error { return nil }
	if err := runSetupStep(&site, startPass(t, &site, steps), site.Path, steps[1]); err != nil || !slices.Equal(pendingInstances(t, "acme"), []string{"eu"}) {
		t.Errorf("err = %v, pending = %v; want eu still pending after a pass without migrate", err, pendingInstances(t, "acme"))
	}
}

// startPass starts a setup pass of steps over the site's main checkout.
func startPass(t *testing.T, site *config.Site, steps []config.FrameworkSetupCmd) *config.InstanceSetupPass {
	t.Helper()
	pass, err := site.StartInstanceSetupPass(site.Path, steps)
	if err != nil {
		t.Fatal(err)
	}
	return pass
}

// A pass needs the steps it runs, not the definition's: one run from a
// definition read apart, as MCP's is, serves an instance that passed them all.
func TestRunSetupStep_needsThePassesOwnSteps(t *testing.T) {
	site := isolateInstanceSite(t)
	withInstanceSetup(t, "migrate", "seed")
	if err := config.MarkInstancePending("acme", "eu"); err != nil {
		t.Fatal(err)
	}
	served := 0
	prevExec, prevApply := setupExecFn, applyInstanceChangeFn
	t.Cleanup(func() { setupExecFn, applyInstanceChangeFn = prevExec, prevApply })
	setupExecFn = func(string, string, ...string) error { return nil }
	applyInstanceChangeFn = func(*config.Site) error { served++; return nil }

	migrate := site.NewInstanceSetup()[:1]
	if err := runSetupStep(&site, startPass(t, &site, migrate), site.Path, migrate[0]); err != nil {
		t.Fatal(err)
	}
	if got := pendingInstances(t, "acme"); len(got) != 0 || served != 1 {
		t.Errorf("pending = %v, served %d times; want eu served once after the pass's one step", got, served)
	}
}

// A store update can leave no step for a pending instance to pass; a pass in
// the main checkout then serves each declared one at once, so none waits forever.
func TestStartInstanceSetupPass_servesThePendingWhenNoStepIsLeft(t *testing.T) {
	site := isolateInstanceSite(t)
	for _, inst := range []string{"eu", "us", "zz"} {
		if err := config.MarkInstancePending("acme", inst); err != nil {
			t.Fatal(err)
		}
	}
	served := 0
	prev := applyInstanceChangeFn
	t.Cleanup(func() { applyInstanceChangeFn = prev })
	applyInstanceChangeFn = func(*config.Site) error { served++; return nil }
	link := []config.FrameworkSetupCmd{{Label: "link", Command: "php artisan storage:link", Default: true}}

	if _, err := site.StartInstanceSetupPass(filepath.Join(site.Path, "..", "acme-feat"), link); err != nil || served != 0 {
		t.Fatalf("err = %v, served %d times; want a worktree's pass to serve nothing", err, served)
	}
	startPass(t, &site, link)
	if got := pendingInstances(t, "acme"); !slices.Equal(got, []string{"zz"}) || served != 1 {
		t.Errorf("pending = %v, served %d times; want eu and us served once and the undeclared zz left", got, served)
	}
}

// The watcher leaves the mark of an instance .lerd.yaml does not declare yet,
// which an add writes after it marks it; removing an instance drops its mark.
func TestInstanceWatch_keepsTheMarkOfAnInstanceNotYetDeclared(t *testing.T) {
	site := isolateInstanceSite(t)
	for _, inst := range []string{"eu", "ap"} {
		if err := config.MarkInstancePending("acme", inst); err != nil {
			t.Fatal(err)
		}
	}
	prev := applyInstanceChangeFn
	t.Cleanup(func() { applyInstanceChangeFn = prev })
	applyInstanceChangeFn = func(*config.Site) error { return nil }

	var w InstanceWatch
	w.Seed(site)
	if err := os.WriteFile(filepath.Join(site.Path, ".lerd.yaml"), []byte("framework: acme\ninstances:\n  us:\n    db: {database: shop_us}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Apply(&site); err != nil {
		t.Fatal(err)
	}
	if got := pendingInstances(t, "acme"); !slices.Equal(got, []string{"ap"}) {
		t.Errorf("pending = %v, want ap kept and the removed eu dropped", got)
	}
}
