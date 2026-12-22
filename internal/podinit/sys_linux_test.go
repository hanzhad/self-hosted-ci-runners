//go:build linux

package podinit

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestPrepareKataFSPropagatesErrorsAndToleratesENOENTOrEINVAL(t *testing.T) {
	// Tolerating ENOENT/EINVAL on unmount while remounting /sys and /sys/fs/cgroup succeeds.
	err := prepareKataFSWith(
		func(target string, _ int) error {
			if target == "/proc/sys" {
				return syscall.EINVAL
			}
			return syscall.ENOENT
		},
		func(_, _ string, _ string, _ uintptr, _ string) error {
			return nil
		},
	)
	if err != nil {
		t.Fatalf("expected ENOENT/EINVAL unmounts to be tolerated, got: %v", err)
	}

	// Non-ENOENT/EINVAL unmount error (e.g. EPERM) must fail.
	err = prepareKataFSWith(
		func(target string, _ int) error {
			if target == "/proc/sys" {
				return syscall.EPERM
			}
			return nil
		},
		func(_, _ string, _ string, _ uintptr, _ string) error { return nil },
	)
	if err == nil {
		t.Fatalf("expected EPERM unmount error to be returned")
	}

	// Remounting /sys rw failing (e.g. EROFS) must fail.
	err = prepareKataFSWith(
		func(_ string, _ int) error { return nil },
		func(_, target, _ string, _ uintptr, _ string) error {
			if target == "/sys" {
				return syscall.EROFS
			}
			return nil
		},
	)
	if err == nil {
		t.Fatalf("expected /sys remount error to be returned")
	}
}

func TestEvacuateCgroupsAtFailsOnNonCreatableRoot(t *testing.T) {
	tmp := t.TempDir()
	// Create a regular file where the cgroup root is expected so MkdirAll(root/runner) fails.
	fileAsRoot := filepath.Join(tmp, "not-a-dir")
	if err := os.WriteFile(fileAsRoot, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := EvacuateCgroupsAt(fileAsRoot); err == nil {
		t.Fatalf("expected EvacuateCgroupsAt to fail when runner cgroup cannot be created")
	}
}

func TestMkdev(t *testing.T) {
	cases := []struct {
		name  string
		major uint32
		minor uint32
		want  uint64
	}{
		{name: "loop-control", major: 10, minor: 237, want: 0x0aed},
		{name: "loop0", major: 7, minor: 0, want: 0x0700},
		{name: "loop5", major: 7, minor: 5, want: 0x0705},
		{name: "high-minor", major: 7, minor: 256, want: 0x100700},
		{name: "high-major", major: 4096, minor: 1, want: (uint64(4096) << 32) | 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := mkdev(tc.major, tc.minor); got != tc.want {
				t.Fatalf("mkdev(%d, %d) = 0x%x, want 0x%x", tc.major, tc.minor, got, tc.want)
			}
		})
	}
}

func TestEnsureDeviceNodeWith(t *testing.T) {
	t.Run("existing-node-skips-mknod", func(t *testing.T) {
		called := false
		err := ensureDeviceNodeWith(
			"/dev/loop-control",
			syscall.S_IFCHR|0o660,
			10, 237,
			func(string) (os.FileInfo, error) { return nil, nil },
			func(string, uint32, int) error {
				called = true
				return nil
			},
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if called {
			t.Fatalf("mknod should not be called when device node already exists")
		}
	})

	t.Run("missing-char-node-calls-mknod", func(t *testing.T) {
		var gotPath string
		var gotMode uint32
		var gotDev int
		err := ensureDeviceNodeWith(
			"/dev/loop-control",
			syscall.S_IFCHR|0o660,
			10, 237,
			func(string) (os.FileInfo, error) { return nil, os.ErrNotExist },
			func(path string, mode uint32, dev int) error {
				gotPath, gotMode, gotDev = path, mode, dev
				return nil
			},
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if gotPath != "/dev/loop-control" || gotMode != syscall.S_IFCHR|0o660 || gotDev != int(mkdev(10, 237)) {
			t.Fatalf("mknod called with (%q, 0%o, 0x%x)", gotPath, gotMode, gotDev)
		}
	})

	t.Run("missing-block-node-tolerates-eexist", func(t *testing.T) {
		var gotPath string
		var gotMode uint32
		var gotDev int
		err := ensureDeviceNodeWith(
			"/dev/loop3",
			syscall.S_IFBLK|0o660,
			7, 3,
			func(string) (os.FileInfo, error) { return nil, os.ErrNotExist },
			func(path string, mode uint32, dev int) error {
				gotPath, gotMode, gotDev = path, mode, dev
				return syscall.EEXIST
			},
		)
		if err != nil {
			t.Fatalf("expected EEXIST to be treated as success, got: %v", err)
		}
		if gotPath != "/dev/loop3" || gotMode != syscall.S_IFBLK|0o660 || gotDev != int(mkdev(7, 3)) {
			t.Fatalf("mknod called with (%q, 0%o, 0x%x)", gotPath, gotMode, gotDev)
		}
	})

	t.Run("mknod-eperm-propagates", func(t *testing.T) {
		err := ensureDeviceNodeWith(
			"/dev/loop0",
			syscall.S_IFBLK|0o660,
			7, 0,
			func(string) (os.FileInfo, error) { return nil, os.ErrNotExist },
			func(string, uint32, int) error { return syscall.EPERM },
		)
		if !errors.Is(err, syscall.EPERM) {
			t.Fatalf("expected EPERM error, got: %v", err)
		}
	})

	t.Run("stat-error-propagates-without-mknod", func(t *testing.T) {
		called := false
		err := ensureDeviceNodeWith(
			"/dev/loop0",
			syscall.S_IFBLK|0o660,
			7, 0,
			func(string) (os.FileInfo, error) { return nil, syscall.EACCES },
			func(string, uint32, int) error {
				called = true
				return nil
			},
		)
		if !errors.Is(err, syscall.EACCES) {
			t.Fatalf("expected EACCES error, got: %v", err)
		}
		if called {
			t.Fatalf("mknod should not be called when stat fails with non-ENOENT")
		}
	})
}

func TestAllocFreeLoopDeviceWith(t *testing.T) {
	t.Run("creates-control-and-block-nodes", func(t *testing.T) {
		type call struct {
			path         string
			mode         uint32
			major, minor uint32
		}
		var calls []call
		dev, err := allocFreeLoopDeviceWith(
			func(path string, mode uint32, major, minor uint32) error {
				calls = append(calls, call{path, mode, major, minor})
				return nil
			},
			func(controlPath string) (int, error) {
				if controlPath != "/dev/loop-control" {
					t.Fatalf("unexpected controlPath: %q", controlPath)
				}
				return 4, nil
			},
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if dev != "/dev/loop4" {
			t.Fatalf("got %q, want /dev/loop4", dev)
		}
		if len(calls) != 2 {
			t.Fatalf("expected 2 ensureNode calls, got %d", len(calls))
		}
		if calls[0] != (call{"/dev/loop-control", syscall.S_IFCHR | 0o660, 10, 237}) {
			t.Fatalf("unexpected first call: %+v", calls[0])
		}
		if calls[1] != (call{"/dev/loop4", syscall.S_IFBLK | 0o660, 7, 4}) {
			t.Fatalf("unexpected second call: %+v", calls[1])
		}
	})

	t.Run("rejects-negative-loop-index", func(t *testing.T) {
		_, err := allocFreeLoopDeviceWith(
			func(string, uint32, uint32, uint32) error { return nil },
			func(string) (int, error) { return -1, nil },
		)
		if err == nil {
			t.Fatalf("expected error for negative loop index")
		}
	})
}

func TestEvacuateCgroupsForProfile(t *testing.T) {
	setupCgroupFixture := func(t *testing.T, procContent string, withControllers bool) (string, string) {
		t.Helper()
		tmp := t.TempDir()
		cgRoot := filepath.Join(tmp, "cgroup")
		if err := os.MkdirAll(cgRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		if withControllers {
			if err := os.WriteFile(filepath.Join(cgRoot, "cgroup.controllers"), []byte("cpu memory pids\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		procPath := filepath.Join(tmp, "proc_self_cgroup")
		if procContent != "" {
			if err := os.WriteFile(procPath, []byte(procContent), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return cgRoot, procPath
	}

	subtreeErr := func(errno syscall.Errno) error {
		return fmt.Errorf("enable cgroup controllers [+cpu]: %w", errno)
	}

	t.Run("kata-profiles-propagate-all-errors", func(t *testing.T) {
		cgRoot, procPath := setupCgroupFixture(t, "0::/\n", true)
		for _, profile := range []string{"", "kata-dragonball", "kata-vz"} {
			if err := evacuateCgroupsForProfileWith(profile, cgRoot, procPath, func(string) error { return nil }); err != nil {
				t.Fatalf("profile %q unexpected error on nil evacuate: %v", profile, err)
			}
			for _, errno := range []syscall.Errno{syscall.EROFS, syscall.EPERM} {
				err := evacuateCgroupsForProfileWith(profile, cgRoot, procPath, func(string) error {
					return subtreeErr(errno)
				})
				if !errors.Is(err, errno) {
					t.Fatalf("profile %q expected %v to fail, got: %v", profile, errno, err)
				}
			}
		}
	})

	t.Run("sysbox-tolerates-EROFS-and-EPERM-when-isolated", func(t *testing.T) {
		cgRoot, procPath := setupCgroupFixture(t, "0::/\n", true)
		for _, errno := range []syscall.Errno{syscall.EROFS, syscall.EPERM} {
			err := evacuateCgroupsForProfileWith("sysbox", cgRoot, procPath, func(string) error {
				return subtreeErr(errno)
			})
			if err != nil {
				t.Fatalf("sysbox isolated expected %v on subtree_control to be tolerated, got: %v", errno, err)
			}
		}
	})

	t.Run("sysbox-fails-when-not-root-cgroup-namespace", func(t *testing.T) {
		for _, procVal := range []string{"0::/docker/12345\n", "1:name=systemd:/\n0::/user.slice\n", ""} {
			cgRoot, procPath := setupCgroupFixture(t, procVal, true)
			for _, errno := range []syscall.Errno{syscall.EROFS, syscall.EPERM} {
				err := evacuateCgroupsForProfileWith("sysbox", cgRoot, procPath, func(string) error {
					return subtreeErr(errno)
				})
				if err == nil {
					t.Fatalf("sysbox with proc=%q expected %v to fail", procVal, errno)
				}
			}
		}
	})

	t.Run("sysbox-fails-when-controllers-file-missing", func(t *testing.T) {
		cgRoot, procPath := setupCgroupFixture(t, "0::/\n", false)
		err := evacuateCgroupsForProfileWith("sysbox", cgRoot, procPath, func(string) error {
			return subtreeErr(syscall.EROFS)
		})
		if err == nil {
			t.Fatalf("sysbox without cgroup.controllers expected error")
		}
	})

	t.Run("sysbox-fails-on-other-errnos-or-non-subtree-errors", func(t *testing.T) {
		cgRoot, procPath := setupCgroupFixture(t, "0::/\n", true)
		if err := evacuateCgroupsForProfileWith("sysbox", cgRoot, procPath, func(string) error {
			return subtreeErr(syscall.EACCES)
		}); !errors.Is(err, syscall.EACCES) {
			t.Fatalf("sysbox expected EACCES to fail, got: %v", err)
		}
		if err := evacuateCgroupsForProfileWith("sysbox", cgRoot, procPath, func(root string) error {
			return fmt.Errorf("mkdir %s/runner: %w", root, syscall.EPERM)
		}); !errors.Is(err, syscall.EPERM) {
			t.Fatalf("sysbox expected mkdir EPERM to fail, got: %v", err)
		}
	})
}

func TestSetupHostCache(t *testing.T) {
	assertSymlinkTarget := func(t *testing.T, linkPath, wantTarget string) {
		t.Helper()
		info, err := os.Lstat(linkPath)
		if err != nil {
			t.Fatalf("Lstat(%q) error = %v", linkPath, err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("%q is not a symlink (mode=%v)", linkPath, info.Mode())
		}
		got, err := os.Readlink(linkPath)
		if err != nil {
			t.Fatalf("Readlink(%q) error = %v", linkPath, err)
		}
		if got != wantTarget {
			t.Fatalf("Readlink(%q) = %q, want %q", linkPath, got, wantTarget)
		}
	}

	t.Run("creates-dirs-and-symlinks-for-all-profiles", func(t *testing.T) {
		for _, profile := range []string{"", "kata-dragonball", "kata-vz", "sysbox"} {
			t.Run("profile-"+profile, func(t *testing.T) {
				tmp := t.TempDir()
				cfg := PodConfig{
					RuntimeProfile: profile,
					CacheDir:       filepath.Join(tmp, "mnt", "cache"),
					ToolcacheDir:   filepath.Join(tmp, "opt", "hostedtoolcache"),
					RunnerHome:     filepath.Join(tmp, "home", "runner"),
					RunnerUID:      os.Getuid(),
					RunnerGID:      os.Getgid(),
				}
				if err := SetupHostCache(cfg); err != nil {
					t.Fatalf("SetupHostCache(%q) error = %v", profile, err)
				}
				xdgTarget := filepath.Join(cfg.CacheDir, "xdg")
				toolTarget := filepath.Join(cfg.CacheDir, "toolcache")
				for _, dir := range []string{xdgTarget, toolTarget} {
					info, err := os.Stat(dir)
					if err != nil || !info.IsDir() {
						t.Fatalf("expected dir %q to exist, err=%v", dir, err)
					}
				}
				assertSymlinkTarget(t, filepath.Join(cfg.RunnerHome, ".cache"), xdgTarget)
				assertSymlinkTarget(t, cfg.ToolcacheDir, toolTarget)
			})
		}
	})

	t.Run("chowns-root-cache-dirs-only-non-recursively", func(t *testing.T) {
		tmp := t.TempDir()
		cfg := PodConfig{
			RuntimeProfile: "kata-dragonball",
			CacheDir:       filepath.Join(tmp, "mnt", "cache"),
			ToolcacheDir:   filepath.Join(tmp, "opt", "hostedtoolcache"),
			RunnerHome:     filepath.Join(tmp, "home", "runner"),
			RunnerUID:      1001,
			RunnerGID:      1001,
		}
		nestedXDG := filepath.Join(cfg.CacheDir, "xdg", "pip")
		nestedTool := filepath.Join(cfg.CacheDir, "toolcache", "node", "22.0.0")
		for _, dir := range []string{nestedXDG, nestedTool} {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		nestedFile := filepath.Join(nestedXDG, "wheel.whl")
		if err := os.WriteFile(nestedFile, []byte("wheel"), 0o644); err != nil {
			t.Fatal(err)
		}

		chowned := map[string][2]int{}
		err := setupHostCacheWith(cfg, func(path string, uid, gid int) error {
			chowned[path] = [2]int{uid, gid}
			return nil
		})
		if err != nil {
			t.Fatalf("setupHostCacheWith() error = %v", err)
		}

		wantChown := map[string][2]int{
			cfg.CacheDir:                          {1001, 1001},
			filepath.Join(cfg.CacheDir, "xdg"):       {1001, 1001},
			filepath.Join(cfg.CacheDir, "toolcache"): {1001, 1001},
		}
		if len(chowned) != len(wantChown) {
			t.Fatalf("chowned paths = %v, want exactly %v", chowned, wantChown)
		}
		for path, wantIDs := range wantChown {
			if gotIDs, ok := chowned[path]; !ok || gotIDs != wantIDs {
				t.Fatalf("chown(%q) = %v (ok=%v), want %v", path, gotIDs, ok, wantIDs)
			}
		}
		for _, untouched := range []string{nestedXDG, nestedTool, nestedFile} {
			if _, ok := chowned[untouched]; ok {
				t.Fatalf("existing cache entry %q must not be chowned recursively", untouched)
			}
		}
	})

	t.Run("idempotent-and-preserves-cached-files", func(t *testing.T) {
		tmp := t.TempDir()
		cfg := PodConfig{
			CacheDir:     filepath.Join(tmp, "mnt", "cache"),
			ToolcacheDir: filepath.Join(tmp, "opt", "hostedtoolcache"),
			RunnerHome:   filepath.Join(tmp, "home", "runner"),
			RunnerUID:    os.Getuid(),
			RunnerGID:    os.Getgid(),
		}
		if err := SetupHostCache(cfg); err != nil {
			t.Fatalf("first SetupHostCache() error = %v", err)
		}
		cachedFile := filepath.Join(cfg.CacheDir, "xdg", "keep.txt")
		if err := os.WriteFile(cachedFile, []byte("cached"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := SetupHostCache(cfg); err != nil {
			t.Fatalf("second SetupHostCache() error = %v", err)
		}
		raw, err := os.ReadFile(filepath.Join(cfg.RunnerHome, ".cache", "keep.txt"))
		if err != nil || string(raw) != "cached" {
			t.Fatalf("expected cached file via symlink, got %q, err=%v", string(raw), err)
		}
	})

	t.Run("replaces-preexisting-dir-file-and-wrong-symlink", func(t *testing.T) {
		tmp := t.TempDir()
		cfg := PodConfig{
			CacheDir:     filepath.Join(tmp, "mnt", "cache"),
			ToolcacheDir: filepath.Join(tmp, "opt", "hostedtoolcache"),
			RunnerHome:   filepath.Join(tmp, "home", "runner"),
			RunnerUID:    os.Getuid(),
			RunnerGID:    os.Getgid(),
		}

		// Pre-populate ~/.cache as a non-empty directory and toolcache as a wrong symlink.
		dotCache := filepath.Join(cfg.RunnerHome, ".cache")
		if err := os.MkdirAll(filepath.Join(dotCache, "nested"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dotCache, "nested", "old.txt"), []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(cfg.ToolcacheDir), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/wrong/target", cfg.ToolcacheDir); err != nil {
			t.Fatal(err)
		}

		if err := SetupHostCache(cfg); err != nil {
			t.Fatalf("SetupHostCache() error = %v", err)
		}
		assertSymlinkTarget(t, dotCache, filepath.Join(cfg.CacheDir, "xdg"))
		assertSymlinkTarget(t, cfg.ToolcacheDir, filepath.Join(cfg.CacheDir, "toolcache"))

		// Replace a regular file at toolcacheDir as well.
		if err := os.Remove(cfg.ToolcacheDir); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfg.ToolcacheDir, []byte("stray-file"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := SetupHostCache(cfg); err != nil {
			t.Fatalf("SetupHostCache() replacing file error = %v", err)
		}
		assertSymlinkTarget(t, cfg.ToolcacheDir, filepath.Join(cfg.CacheDir, "toolcache"))
	})

	t.Run("zero-value-fallbacks", func(t *testing.T) {
		cacheDir, toolcacheDir, runnerHome := resolveHostCachePaths(PodConfig{})
		if cacheDir != DefaultCacheDir || toolcacheDir != DefaultToolcacheDir || runnerHome != DefaultRunnerHome {
			t.Fatalf("resolveHostCachePaths(PodConfig{}) = (%q, %q, %q), want (%q, %q, %q)",
				cacheDir, toolcacheDir, runnerHome, DefaultCacheDir, DefaultToolcacheDir, DefaultRunnerHome)
		}
	})

	t.Run("propagates-mkdir-and-chown-errors", func(t *testing.T) {
		tmp := t.TempDir()
		fileAsCache := filepath.Join(tmp, "cache-file")
		if err := os.WriteFile(fileAsCache, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := SetupHostCache(PodConfig{
			CacheDir:     fileAsCache,
			ToolcacheDir: filepath.Join(tmp, "opt", "hostedtoolcache"),
			RunnerHome:   filepath.Join(tmp, "home", "runner"),
		}); err == nil {
			t.Fatalf("expected SetupHostCache to fail when CacheDir is a regular file")
		}

		cfg := PodConfig{
			CacheDir:     filepath.Join(tmp, "mnt", "cache"),
			ToolcacheDir: filepath.Join(tmp, "opt", "hostedtoolcache"),
			RunnerHome:   filepath.Join(tmp, "home", "runner"),
			RunnerUID:    1001,
			RunnerGID:    1001,
		}
		err := setupHostCacheWith(cfg, func(string, int, int) error {
			return syscall.EPERM
		})
		if !errors.Is(err, syscall.EPERM) {
			t.Fatalf("expected EPERM from chown, got %v", err)
		}
	})
}

func TestEnsureSymlinkLstatErrorDoesNotRemoveExistingPath(t *testing.T) {
	tmp := t.TempDir()
	linkPath := filepath.Join(tmp, "home", "runner", ".cache")
	removed := false
	symlinked := false

	err := ensureSymlinkWith(
		"/mnt/cache/xdg",
		linkPath,
		1001, 1001,
		func(string) (os.FileInfo, error) {
			return nil, syscall.EACCES
		},
		os.Readlink,
		func(string) error {
			removed = true
			return nil
		},
		func(string, string) error {
			symlinked = true
			return nil
		},
		os.Lchown,
	)
	if !errors.Is(err, syscall.EACCES) {
		t.Fatalf("expected EACCES error, got %v", err)
	}
	if removed || symlinked {
		t.Fatalf("must not remove or symlink when Lstat fails with non-ErrNotExist (removed=%v symlinked=%v)", removed, symlinked)
	}
}

func TestMaterializeUpperLayerFileReplacesInodeAndPreservesContentAndMode(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "extended_states")
	const wantContent = "Package: foo\nAuto-Installed: 1\n"
	const wantMode = os.FileMode(0o640)

	if err := os.WriteFile(path, []byte(wantContent), wantMode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, wantMode); err != nil {
		t.Fatal(err)
	}

	// Hold an open read-only fd so the filesystem cannot reuse the old inode.
	oldFD, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = oldFD.Close() })

	oldInfo, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	oldStat, ok := oldInfo.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("expected *syscall.Stat_t, got %T", oldInfo.Sys())
	}

	if err := materializeUpperLayerFile(path); err != nil {
		t.Fatalf("materializeUpperLayerFile(%q) error = %v", path, err)
	}

	gotBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%q) error = %v", path, err)
	}
	if string(gotBytes) != wantContent {
		t.Fatalf("content = %q, want %q", string(gotBytes), wantContent)
	}

	newInfo, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("Lstat(%q) error = %v", path, err)
	}
	if gotMode := newInfo.Mode().Perm(); gotMode != wantMode {
		t.Fatalf("mode = %#o, want %#o", gotMode, wantMode)
	}
	newStat, ok := newInfo.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("expected *syscall.Stat_t, got %T", newInfo.Sys())
	}
	if newStat.Ino == oldStat.Ino {
		t.Fatalf("expected inode to change after materialization, got %d", newStat.Ino)
	}
}

func TestMaterializeUpperLayerFileToleratesMissingAndSkipsNonRegular(t *testing.T) {
	t.Run("missing-path", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "does-not-exist")
		if err := materializeUpperLayerFile(missing); err != nil {
			t.Fatalf("expected missing path to return nil, got %v", err)
		}
		if _, err := os.Lstat(missing); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected missing path to stay absent, got err=%v", err)
		}
	})

	t.Run("directory", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "dir")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		oldInfo, err := os.Lstat(dir)
		if err != nil {
			t.Fatal(err)
		}
		oldStat := oldInfo.Sys().(*syscall.Stat_t)

		if err := materializeUpperLayerFile(dir); err != nil {
			t.Fatalf("expected directory to return nil, got %v", err)
		}

		newInfo, err := os.Lstat(dir)
		if err != nil {
			t.Fatalf("Lstat(%q) error = %v", dir, err)
		}
		if !newInfo.IsDir() {
			t.Fatalf("expected %q to remain a directory", dir)
		}
		if newStat := newInfo.Sys().(*syscall.Stat_t); newStat.Ino != oldStat.Ino {
			t.Fatalf("expected directory inode to stay %d, got %d", oldStat.Ino, newStat.Ino)
		}
	})

	t.Run("symlink", func(t *testing.T) {
		tmp := t.TempDir()
		target := filepath.Join(tmp, "target")
		if err := os.WriteFile(target, []byte("target-data"), 0o644); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(tmp, "link")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}

		if err := materializeUpperLayerFile(link); err != nil {
			t.Fatalf("expected symlink to return nil, got %v", err)
		}

		info, err := os.Lstat(link)
		if err != nil {
			t.Fatalf("Lstat(%q) error = %v", link, err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("expected %q to remain a symlink, mode=%v", link, info.Mode())
		}
		gotTarget, err := os.Readlink(link)
		if err != nil {
			t.Fatalf("Readlink(%q) error = %v", link, err)
		}
		if gotTarget != target {
			t.Fatalf("Readlink(%q) = %q, want %q", link, gotTarget, target)
		}
	})
}

func TestPrepareKataFSWithPathsMaterializesAndPropagatesErrors(t *testing.T) {
	t.Run("materializes-after-remounts", func(t *testing.T) {
		tmp := t.TempDir()
		path := filepath.Join(tmp, "extended_states")
		if err := os.WriteFile(path, []byte("Package: bar\nAuto-Installed: 0\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		oldFD, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = oldFD.Close() })

		oldInfo, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		oldIno := oldInfo.Sys().(*syscall.Stat_t).Ino

		var remounts []string
		err = prepareKataFSWithPaths(
			func(string, int) error { return nil },
			func(_, target, _ string, _ uintptr, _ string) error {
				remounts = append(remounts, target)
				info, serr := os.Lstat(path)
				if serr != nil {
					t.Fatalf("Lstat(%q) during remount %q error = %v", path, target, serr)
				}
				if gotIno := info.Sys().(*syscall.Stat_t).Ino; gotIno != oldIno {
					t.Fatalf("file materialized before remount %q completed (old=%d, got=%d)", target, oldIno, gotIno)
				}
				return nil
			},
			[]string{path},
		)
		if err != nil {
			t.Fatalf("prepareKataFSWithPaths() error = %v", err)
		}
		if len(remounts) != 2 || remounts[0] != "/sys" || remounts[1] != "/sys/fs/cgroup" {
			t.Fatalf("unexpected remount order: %v", remounts)
		}

		newInfo, err := os.Lstat(path)
		if err != nil {
			t.Fatalf("Lstat(%q) after prepareKataFSWithPaths error = %v", path, err)
		}
		if newIno := newInfo.Sys().(*syscall.Stat_t).Ino; newIno == oldIno {
			t.Fatalf("expected file inode to change after prepareKataFSWithPaths, stayed %d", oldIno)
		}
	})

	t.Run("propagates-materialization-error", func(t *testing.T) {
		tmp := t.TempDir()
		notADir := filepath.Join(tmp, "not-a-dir")
		if err := os.WriteFile(notADir, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		badPath := filepath.Join(notADir, "extended_states")

		err := prepareKataFSWithPaths(
			func(string, int) error { return nil },
			func(_, _, _ string, _ uintptr, _ string) error { return nil },
			[]string{badPath},
		)
		if err == nil {
			t.Fatalf("expected prepareKataFSWithPaths to return error when materialization fails")
		}
	})
}
