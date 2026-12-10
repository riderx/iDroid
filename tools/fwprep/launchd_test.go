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
	cache := filepath.Join(xpc, "launchd.plist")
	firmware := map[string]any{"Label": "com.apple.lsd", "Program": "/usr/libexec/lsd"}
	if err := writePlist(cache, map[string]any{"LaunchDaemons": map[string]any{
		"/System/Library/LaunchDaemons/com.apple.lsd.plist": firmware}}); err != nil {
		t.Fatal(err)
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
	lds := doc["LaunchDaemons"].(map[string]any)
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
