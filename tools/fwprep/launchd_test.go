// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/blacktop/go-plist"
)

func TestEnsureOwnJobs(t *testing.T) {
	root := t.TempDir()
	xpc := filepath.Join(root, "System/Library/xpc")
	if err := os.MkdirAll(xpc, 0o755); err != nil {
		t.Fatal(err)
	}
	libexec := filepath.Join(root, "usr/libexec")
	if err := os.MkdirAll(libexec, 0o755); err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(xpc, "launchd.plist")
	firmware := map[string]any{"Label": "com.apple.lsd", "Program": "/usr/libexec/lsd"}
	if err := writePlist(cache, map[string]any{"LaunchDaemons": map[string]any{
		"/System/Library/LaunchDaemons/com.apple.lsd.plist": firmware}}); err != nil {
		t.Fatal(err)
	}
	// Without the installer binary present, ensureOwnJobs leaves launchd.plist untouched.
	if err := ensureOwnJobs(root); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(cache)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if _, err := plist.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	lds := doc["LaunchDaemons"].(map[string]any)
	if lds[installerJobKey] != nil {
		t.Fatalf("installer job registered without binary: %#v", lds[installerJobKey])
	}

	if err := os.WriteFile(filepath.Join(libexec, "idroid-installd"), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := ensureOwnJobs(root); err != nil {
		t.Fatal(err)
	}
	raw, err = os.ReadFile(cache)
	if err != nil {
		t.Fatal(err)
	}
	doc = nil
	if _, err := plist.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	lds = doc["LaunchDaemons"].(map[string]any)
	if !reflect.DeepEqual(lds[installerJobKey], installerJob()) {
		t.Errorf("installer job = %#v", lds[installerJobKey])
	}
	if !reflect.DeepEqual(lds["/System/Library/LaunchDaemons/com.apple.lsd.plist"], firmware) {
		t.Errorf("firmware job changed: %#v", lds["/System/Library/LaunchDaemons/com.apple.lsd.plist"])
	}

	// Once there, the cache is left as it is.
	st, _ := os.Stat(cache)
	if err := os.Chtimes(cache, st.ModTime().Add(-3600e9), st.ModTime().Add(-3600e9)); err != nil {
		t.Fatal(err)
	}
	before, _ := os.Stat(cache)
	if err := ensureOwnJobs(root); err != nil {
		t.Fatal(err)
	}
	after, _ := os.Stat(cache)
	if !after.ModTime().Equal(before.ModTime()) {
		t.Error("the cache was written again")
	}
}

func TestEnsureOwnJobsNoCache(t *testing.T) {
	if err := ensureOwnJobs(t.TempDir()); err != nil {
		t.Fatal(err)
	}
}

func TestDNSJob(t *testing.T) {
	root := t.TempDir()
	cache := filepath.Join(root, "System/Library/xpc/launchd.plist")
	daemon := filepath.Join(root, "usr/libexec/idroid-dns")
	for _, file := range []string{cache, daemon} {
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	const service = "com.apple.dnssd.service"
	const control = "com.apple.mDNSResponder.control"
	mdns := map[string]any{"MachServices": map[string]any{service: true, control: true}}
	if err := writePlist(cache, map[string]any{"LaunchDaemons": map[string]any{mdnsJobKey: mdns}}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(daemon, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, installed := range []bool{true, true, false} {
		if !installed {
			if err := os.Remove(daemon); err != nil {
				t.Fatal(err)
			}
		}
		if err := ensureOwnJobs(root); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(cache)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if _, err := plist.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		jobs := doc["LaunchDaemons"].(map[string]any)
		services := jobs[mdnsJobKey].(map[string]any)["MachServices"].(map[string]any)
		job, ok := jobs[dnsJobKey].(map[string]any)
		if ok != installed || services[control] != true || (services[service] == true) == installed {
			t.Fatalf("installed=%t: DNS job %#v, mDNS services %#v", installed, job, services)
		}
		if installed && job["MachServices"].(map[string]any)[service] != true {
			t.Fatal("bridge did not claim DNS-SD")
		}
	}
}

func TestDisableDaemonsReenablesChronod(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "disabled.plist")
	initial := map[string]any{
		"com.apple.chronod":           true,
		"com.apple.dasd":              true,
		"com.example.system-disabled": true,
	}
	b, err := plist.MarshalIndent(initial, plist.XMLFormat, "\t")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := disableDaemons(dir); err != nil {
		t.Fatalf("disableDaemons: %v", err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if _, err := plist.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	for _, lbl := range launchdReenabledLabels {
		if _, ok := got[lbl]; ok {
			t.Fatalf("re-enabled label %q still present in disabled.plist", lbl)
		}
	}
	if _, ok := got["com.apple.chronod"]; ok {
		t.Fatal("com.apple.chronod still present in disabled.plist")
	}
	if got["com.apple.coreduetd"] != true {
		t.Fatalf("disabled label com.apple.coreduetd missing: %#v", got["com.apple.coreduetd"])
	}
	if got["com.example.system-disabled"] != true {
		t.Fatalf("system-disabled label not preserved: %#v", got["com.example.system-disabled"])
	}
	if _, err := os.Stat(filepath.Join(dir, "disabled.migrated")); err != nil {
		t.Fatalf("disabled.migrated missing: %v", err)
	}
}

func TestSyncLaunchdUpgradeFromPreviousVersion(t *testing.T) {
	root := t.TempDir()
	xpcDir := filepath.Join(root, "System/Library/xpc")
	dbDir := filepath.Join(root, "private/var/db/com.apple.xpc.launchd")
	dnsDaemon := filepath.Join(root, "usr/libexec/idroid-dns")
	for _, dir := range []string{xpcDir, dbDir, filepath.Dir(dnsDaemon)} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(dnsDaemon), "idroid-installd"), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dnsDaemon, nil, 0o755); err != nil {
		t.Fatal(err)
	}

	const chronodKey = "/System/Library/LaunchDaemons/com.apple.chronod.plist"
	const coreduetKey = "/System/Library/LaunchDaemons/com.apple.coreduetd.plist"
	const service = "com.apple.dnssd.service"
	const control = "com.apple.mDNSResponder.control"

	// Original firmware launchd.plist.orig contains chronod, coreduetd, and mDNSResponder.
	origDoc := map[string]any{
		"LaunchDaemons": map[string]any{
			chronodKey: map[string]any{
				"Label":        "com.apple.chronod",
				"RunAtLoad":    true,
				"KeepAlive":    true,
				"LaunchEvents": map[string]any{"com.apple.notifyd.matching": map[string]any{}},
				"MachServices": map[string]any{"com.apple.chrono.widgetcenterconnection": true},
			},
			coreduetKey: map[string]any{
				"Label":        "com.apple.coreduetd",
				"RunAtLoad":    true,
				"MachServices": map[string]any{"com.apple.coreduetd": true},
			},
			mdnsJobKey: map[string]any{
				"Label":        "com.apple.mDNSResponder.reloaded",
				"MachServices": map[string]any{service: true, control: true},
			},
		},
	}
	cachePath := filepath.Join(xpcDir, "launchd.plist")
	if err := writePlist(cachePath+".orig", origDoc); err != nil {
		t.Fatal(err)
	}

	// Simulate an existing p1-2-v5 root: chronod pruned from launchd.plist, own jobs already registered,
	// and chronod marked disabled in disabled.plist.
	v5Doc := map[string]any{
		"LaunchDaemons": map[string]any{
			mdnsJobKey: map[string]any{
				"Label":        "com.apple.mDNSResponder.reloaded",
				"MachServices": map[string]any{control: true},
			},
			installerJobKey: installerJob(),
			dnsJobKey: map[string]any{
				"Label":            "dev.idroid.dns",
				"ProgramArguments": []any{"/usr/libexec/idroid-dns"},
				"UserName":         "mobile",
				"MachServices":     map[string]any{service: true},
			},
		},
	}
	if err := writePlist(cachePath, v5Doc); err != nil {
		t.Fatal(err)
	}
	stampPath := filepath.Join(xpcDir, ".launchd.pruned")
	if err := os.WriteFile(stampPath, []byte("p1-2-v5\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	disabledPath := filepath.Join(dbDir, "disabled.plist")
	disabledBytes, err := plist.MarshalIndent(map[string]any{
		"com.apple.chronod":           true,
		"com.apple.coreduetd":         true,
		"com.example.system-disabled": true,
	}, plist.XMLFormat, "\t")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(disabledPath, disabledBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := syncLaunchd(root); err != nil {
		t.Fatalf("syncLaunchd: %v", err)
	}

	// Stamp updated to current launchdPruneVersion.
	if b, err := os.ReadFile(stampPath); err != nil || string(b) != launchdPruneVersion {
		t.Fatalf("stamp = %q (%v), want %q", string(b), err, launchdPruneVersion)
	}

	// launchd.plist re-pruned from .orig: chronod restored on-demand, coreduetd still pruned, own jobs kept.
	raw, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	var gotCache map[string]any
	if _, err := plist.Unmarshal(raw, &gotCache); err != nil {
		t.Fatal(err)
	}
	lds := gotCache["LaunchDaemons"].(map[string]any)
	chronod, ok := lds[chronodKey].(map[string]any)
	if !ok {
		t.Fatal("chronod was not restored to launchd.plist on upgrade")
	}
	for _, k := range []string{"RunAtLoad", "KeepAlive", "LaunchEvents"} {
		if _, ok := chronod[k]; ok {
			t.Fatalf("restored chronod still has %s", k)
		}
	}
	if ms, ok := chronod["MachServices"].(map[string]any); !ok || ms["com.apple.chrono.widgetcenterconnection"] != true {
		t.Fatalf("restored chronod MachServices lost: %#v", chronod)
	}
	if _, ok := lds[coreduetKey]; ok {
		t.Fatal("coreduetd should remain pruned")
	}
	if !reflect.DeepEqual(lds[installerJobKey], installerJob()) {
		t.Fatalf("installer job not preserved: %#v", lds[installerJobKey])
	}
	dnsJob, ok := lds[dnsJobKey].(map[string]any)
	if !ok || dnsJob["MachServices"].(map[string]any)[service] != true {
		t.Fatalf("DNS job not preserved: %#v", lds[dnsJobKey])
	}
	mdnsServices := lds[mdnsJobKey].(map[string]any)["MachServices"].(map[string]any)
	if mdnsServices[service] != nil || mdnsServices[control] != true {
		t.Fatalf("mDNS services unexpected: %#v", mdnsServices)
	}

	// disabled.plist updated: chronod removed, coreduetd and system-disabled kept.
	rawDisabled, err := os.ReadFile(disabledPath)
	if err != nil {
		t.Fatal(err)
	}
	var gotDisabled map[string]any
	if _, err := plist.Unmarshal(rawDisabled, &gotDisabled); err != nil {
		t.Fatal(err)
	}
	if _, ok := gotDisabled["com.apple.chronod"]; ok {
		t.Fatal("chronod was not removed from disabled.plist on upgrade")
	}
	if gotDisabled["com.apple.coreduetd"] != true {
		t.Fatalf("coreduetd missing from disabled.plist: %#v", gotDisabled["com.apple.coreduetd"])
	}
	if gotDisabled["com.example.system-disabled"] != true {
		t.Fatalf("system-disabled label lost from disabled.plist: %#v", gotDisabled["com.example.system-disabled"])
	}

	// Subsequent syncLaunchd at matching version is a clean no-op (rewrites neither file).
	for _, p := range []string{cachePath, disabledPath} {
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		older := st.ModTime().Add(-3600e9)
		if err := os.Chtimes(p, older, older); err != nil {
			t.Fatal(err)
		}
	}
	cacheBefore, _ := os.Stat(cachePath)
	disabledBefore, _ := os.Stat(disabledPath)
	if err := syncLaunchd(root); err != nil {
		t.Fatalf("second syncLaunchd: %v", err)
	}
	cacheAfter, _ := os.Stat(cachePath)
	disabledAfter, _ := os.Stat(disabledPath)
	if !cacheAfter.ModTime().Equal(cacheBefore.ModTime()) {
		t.Error("launchd.plist rewritten on no-op syncLaunchd")
	}
	if !disabledAfter.ModTime().Equal(disabledBefore.ModTime()) {
		t.Error("disabled.plist rewritten on no-op syncLaunchd")
	}
}

func TestSyncLaunchdRetriesStaleDisabledPlistWhenCacheIsCurrent(t *testing.T) {
	root := t.TempDir()
	xpcDir := filepath.Join(root, "System/Library/xpc")
	dbDir := filepath.Join(root, "private/var/db/com.apple.xpc.launchd")
	if err := os.MkdirAll(xpcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		t.Fatal(err)
	}
	libexecDir := filepath.Join(root, "usr/libexec")
	if err := os.MkdirAll(libexecDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(libexecDir, "idroid-installd"), nil, 0o755); err != nil {
		t.Fatal(err)
	}

	const chronodKey = "/System/Library/LaunchDaemons/com.apple.chronod.plist"
	// Simulate an upgrade killed after pruneLaunchdCache wrote launchd.plist and .launchd.pruned,
	// before disableDaemons updated disabled.plist.
	origDoc := map[string]any{
		"LaunchDaemons": map[string]any{
			chronodKey: map[string]any{
				"Label":        "com.apple.chronod",
				"MachServices": map[string]any{"com.apple.chrono.widgetcenterconnection": true},
			},
			installerJobKey: installerJob(),
		},
	}
	bin, err := plist.Marshal(origDoc, plist.BinaryFormat)
	if err != nil {
		t.Fatal(err)
	}
	cachePath := filepath.Join(xpcDir, "launchd.plist")
	if err := os.WriteFile(cachePath+".orig", bin, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cachePath, bin, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(xpcDir, ".launchd.pruned"), []byte(launchdPruneVersion), 0o644); err != nil {
		t.Fatal(err)
	}
	// Stale disabled.plist still disabling chronod.
	disabledPath := filepath.Join(dbDir, "disabled.plist")
	staleDisabled, err := plist.MarshalIndent(map[string]any{
		"com.apple.chronod":           true,
		"com.apple.coreduetd":         true,
		"com.example.system-disabled": true,
	}, plist.XMLFormat, "\t")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(disabledPath, staleDisabled, 0o644); err != nil {
		t.Fatal(err)
	}

	st, err := os.Stat(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	older := st.ModTime().Add(-3600e9)
	if err := os.Chtimes(cachePath, older, older); err != nil {
		t.Fatal(err)
	}
	cacheBefore, _ := os.Stat(cachePath)

	if err := syncLaunchd(root); err != nil {
		t.Fatalf("syncLaunchd retry: %v", err)
	}

	// Cache was already current so it should not have been rewritten.
	cacheAfter, _ := os.Stat(cachePath)
	if !cacheAfter.ModTime().Equal(cacheBefore.ModTime()) {
		t.Error("current launchd.plist rewritten during disabled.plist retry")
	}

	// disabled.plist updated atomically and disabled.migrated present.
	if _, err := os.Stat(filepath.Join(dbDir, "disabled.migrated")); err != nil {
		t.Fatalf("disabled.migrated missing: %v", err)
	}
	if matches, err := filepath.Glob(filepath.Join(dbDir, ".*.tmp-*")); err != nil || len(matches) > 0 {
		t.Fatalf("temporary files left behind: %v (%v)", matches, err)
	}
	rawDisabled, err := os.ReadFile(disabledPath)
	if err != nil {
		t.Fatal(err)
	}
	var gotDisabled map[string]any
	if _, err := plist.Unmarshal(rawDisabled, &gotDisabled); err != nil {
		t.Fatal(err)
	}
	if _, ok := gotDisabled["com.apple.chronod"]; ok {
		t.Fatal("chronod was not removed from stale disabled.plist on retry")
	}
	if gotDisabled["com.apple.coreduetd"] != true {
		t.Fatalf("coreduetd missing after retry: %#v", gotDisabled["com.apple.coreduetd"])
	}
	if gotDisabled["com.example.system-disabled"] != true {
		t.Fatalf("system-disabled label lost after retry: %#v", gotDisabled["com.example.system-disabled"])
	}
}

func TestDisableDaemonsRecoversMalformedPlistWithBackup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "disabled.plist")
	const corrupt = "truncated <plist"
	if err := os.WriteFile(path, []byte(corrupt), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := disableDaemons(dir); err != nil {
		t.Fatalf("disableDaemons on malformed plist: %v", err)
	}
	// Original raw bytes preserved in disabled.plist.corrupt.
	if b, err := os.ReadFile(path + ".corrupt"); err != nil || string(b) != corrupt {
		t.Fatalf("corrupt backup = %q (%v), want %q", string(b), err, corrupt)
	}
	// Fresh defaults plist written atomically and stamped.
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if _, err := plist.Unmarshal(raw, &got); err != nil {
		t.Fatalf("rebuilt disabled.plist invalid: %v", err)
	}
	if got["com.apple.coreduetd"] != true {
		t.Fatalf("coreduetd missing in rebuilt disabled.plist: %#v", got["com.apple.coreduetd"])
	}
	if _, ok := got["com.apple.chronod"]; ok {
		t.Fatal("chronod should not be disabled in rebuilt disabled.plist")
	}
	if _, err := os.Stat(filepath.Join(dir, "disabled.migrated")); err != nil {
		t.Fatalf("disabled.migrated missing: %v", err)
	}
}

func TestSyncLaunchdRegistersOwnJobsWhenDisableDaemonsReadFails(t *testing.T) {
	for _, tc := range []struct {
		name         string
		cacheVersion string
	}{
		{name: "upgraded_cache", cacheVersion: "p1-2-v5\n"},
		{name: "current_cache_with_new_binaries", cacheVersion: launchdPruneVersion},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			xpcDir := filepath.Join(root, "System/Library/xpc")
			dbDir := filepath.Join(root, "private/var/db/com.apple.xpc.launchd")
			libexecDir := filepath.Join(root, "usr/libexec")
			for _, d := range []string{xpcDir, dbDir, libexecDir} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(libexecDir, "idroid-installd"), nil, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(libexecDir, "idroid-dns"), nil, 0o755); err != nil {
				t.Fatal(err)
			}

			const service = "com.apple.dnssd.service"
			baseDoc := map[string]any{
				"LaunchDaemons": map[string]any{
					mdnsJobKey: map[string]any{
						"Label":        "com.apple.mDNSResponder",
						"MachServices": map[string]any{service: true},
					},
				},
			}
			baseBytes, err := plist.Marshal(baseDoc, plist.BinaryFormat)
			if err != nil {
				t.Fatal(err)
			}
			cachePath := filepath.Join(xpcDir, "launchd.plist")
			if err := os.WriteFile(cachePath+".orig", baseBytes, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(cachePath, baseBytes, 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(xpcDir, ".launchd.pruned"), []byte(tc.cacheVersion), 0o644); err != nil {
				t.Fatal(err)
			}
			// Simulate an unreadable disabled.plist (directory -> EISDIR, reliable even as root).
			disabledPath := filepath.Join(dbDir, "disabled.plist")
			if err := os.Mkdir(disabledPath, 0o755); err != nil {
				t.Fatal(err)
			}

			if err := syncLaunchd(root); err == nil {
				t.Fatal("expected syncLaunchd to fail on unreadable disabled.plist")
			}

			// Unreadable disabled.plist was NOT replaced.
			if st, err := os.Stat(disabledPath); err != nil || !st.IsDir() {
				t.Fatalf("disabled.plist altered on read error: st=%v err=%v", st, err)
			}

			// launchd.plist has both iDroid jobs registered even though disableDaemons failed.
			raw, err := os.ReadFile(cachePath)
			if err != nil {
				t.Fatal(err)
			}
			var gotCache map[string]any
			if _, err := plist.Unmarshal(raw, &gotCache); err != nil {
				t.Fatal(err)
			}
			lds := gotCache["LaunchDaemons"].(map[string]any)
			if !reflect.DeepEqual(lds[installerJobKey], installerJob()) {
				t.Fatalf("installer job missing after failed disableDaemons: %#v", lds[installerJobKey])
			}
			if _, ok := lds[dnsJobKey].(map[string]any); !ok {
				t.Fatalf("DNS job missing after failed disableDaemons: %#v", lds[dnsJobKey])
			}
		})
	}
}

func TestSyncLaunchdHealsDisabledPlistOverwrittenAfterV6Boot(t *testing.T) {
	root := t.TempDir()
	xpcDir := filepath.Join(root, "System/Library/xpc")
	dbDir := filepath.Join(root, "private/var/db/com.apple.xpc.launchd")
	for _, d := range []string{xpcDir, dbDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	origDoc := map[string]any{
		"LaunchDaemons": map[string]any{
			"/System/Library/LaunchDaemons/com.apple.chronod.plist": map[string]any{
				"Label":        "com.apple.chronod",
				"RunAtLoad":    true,
				"MachServices": map[string]any{"com.apple.chronoservices": true},
			},
			"/System/Library/LaunchDaemons/com.apple.coreduetd.plist": map[string]any{
				"Label": "com.apple.coreduetd",
			},
		},
	}
	origBytes, err := plist.Marshal(origDoc, plist.BinaryFormat)
	if err != nil {
		t.Fatal(err)
	}
	cachePath := filepath.Join(xpcDir, "launchd.plist")
	if err := os.WriteFile(cachePath, origBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// First v6 boot brings cache and disabled.plist up to date.
	if err := syncLaunchd(root); err != nil {
		t.Fatalf("initial syncLaunchd: %v", err)
	}

	// Simulate an overlapping v5 scripts/prepare-data.sh resuming after the v6 boot and
	// writing com.apple.chronod=true back to disabled.plist while launchd.plist stays v6.
	disabledPath := filepath.Join(dbDir, "disabled.plist")
	if err := writePlist(disabledPath, map[string]any{
		"com.apple.chronod":  true,
		"com.example.custom": true,
	}); err != nil {
		t.Fatal(err)
	}

	if err := syncLaunchd(root); err != nil {
		t.Fatalf("healing syncLaunchd: %v", err)
	}

	rawDisabled, err := os.ReadFile(disabledPath)
	if err != nil {
		t.Fatal(err)
	}
	var gotDisabled map[string]any
	if _, err := plist.Unmarshal(rawDisabled, &gotDisabled); err != nil {
		t.Fatal(err)
	}
	if _, stillDisabled := gotDisabled["com.apple.chronod"]; stillDisabled {
		t.Fatal("com.apple.chronod remained disabled after subsequent v6 syncLaunchd")
	}
	if gotDisabled["com.example.custom"] != true {
		t.Fatal("unrelated custom disabled override was lost")
	}
	if gotDisabled["com.apple.coreduetd"] != true {
		t.Fatalf("coreduetd missing after healing syncLaunchd: %#v", gotDisabled["com.apple.coreduetd"])
	}
}

func TestSyncLaunchdRebuildsCacheWhenV5OverwritesLiveCacheUnderV6Stamp(t *testing.T) {
	root := t.TempDir()
	xpcDir := filepath.Join(root, "System/Library/xpc")
	dbDir := filepath.Join(root, "private/var/db/com.apple.xpc.launchd")
	libexecDir := filepath.Join(root, "usr/libexec")
	for _, d := range []string{xpcDir, dbDir, libexecDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(libexecDir, "idroid-installd"), nil, 0o755); err != nil {
		t.Fatal(err)
	}

	const chronodKey = "/System/Library/LaunchDaemons/com.apple.chronod.plist"
	origDoc := map[string]any{
		"LaunchDaemons": map[string]any{
			chronodKey: map[string]any{
				"Label":        "com.apple.chronod",
				"RunAtLoad":    true,
				"MachServices": map[string]any{"com.apple.chrono.widgetcenterconnection": true},
			},
			"/System/Library/LaunchDaemons/com.apple.coreduetd.plist": map[string]any{
				"Label": "com.apple.coreduetd",
			},
		},
	}
	origBytes, err := plist.Marshal(origDoc, plist.BinaryFormat)
	if err != nil {
		t.Fatal(err)
	}
	cachePath := filepath.Join(xpcDir, "launchd.plist")
	if err := os.WriteFile(cachePath, origBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	// Complete a normal v6 sync so launchd.plist.orig, launchd.plist, and .launchd.pruned (v6) exist.
	if err := syncLaunchd(root); err != nil {
		t.Fatalf("initial syncLaunchd: %v", err)
	}

	// Simulate an overlapping v5 job update publishing a v5 launchd.plist (without chronod)
	// while leaving the v6 .launchd.pruned stamp untouched.
	v5Bytes, err := plist.Marshal(map[string]any{
		"LaunchDaemons": map[string]any{
			installerJobKey: installerJob(),
		},
	}, plist.BinaryFormat)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cachePath, v5Bytes, 0o644); err != nil {
		t.Fatal(err)
	}

	if err := syncLaunchd(root); err != nil {
		t.Fatalf("healing syncLaunchd: %v", err)
	}

	rawCache, err := os.ReadFile(cachePath)
	if err != nil {
		t.Fatal(err)
	}
	var gotCache map[string]any
	if _, err := plist.Unmarshal(rawCache, &gotCache); err != nil {
		t.Fatal(err)
	}
	lds := gotCache["LaunchDaemons"].(map[string]any)
	if _, ok := lds[chronodKey]; !ok {
		t.Fatal("chronod was not restored when v5 overwrote live launchd.plist under v6 stamp")
	}
	if !reflect.DeepEqual(lds[installerJobKey], installerJob()) {
		t.Fatalf("installer job not preserved after cache rebuild: %#v", lds[installerJobKey])
	}
}

func TestWriteFileAtomicIfAbsentPreservesExisting(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "launchd.plist.orig")
	if err := writeFileAtomicIfAbsent(path, []byte("original-firmware"), 0o644); err != nil {
		t.Fatalf("initial writeFileAtomicIfAbsent: %v", err)
	}
	if err := writeFileAtomicIfAbsent(path, []byte("pruned-cache"), 0o644); err != nil {
		t.Fatalf("second writeFileAtomicIfAbsent: %v", err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "original-firmware" {
		t.Fatalf("content = %q (%v), want %q", string(b), err, "original-firmware")
	}
	if matches, err := filepath.Glob(filepath.Join(dir, ".*.tmp-*")); err != nil || len(matches) > 0 {
		t.Fatalf("temporary files left behind: %v (%v)", matches, err)
	}
}
