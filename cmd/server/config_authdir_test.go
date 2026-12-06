package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMain(m *testing.M) {
	_ = os.Setenv("WB2A_NO_AUTH_MIGRATION", "1")
	os.Exit(m.Run())
}

func isolateUserDirs(t *testing.T, root string) {
	t.Helper()
	t.Setenv("APPDATA", filepath.Join(root, "appdata"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg"))
	t.Setenv("HOME", root)
	t.Setenv("WB2A_AUTH_DIR", "")
	t.Setenv("WB2A_NO_AUTH_MIGRATION", "")
	t.Chdir(root)
}

// setAuthDirGOOS 伪装平台：桌面布局只在 Windows 生效，用例要在 Linux CI 上验那一支。
func setAuthDirGOOS(t *testing.T, goos string) {
	t.Helper()
	prev := authDirDesktopGOOS
	authDirDesktopGOOS = goos
	t.Cleanup(func() { authDirDesktopGOOS = prev })
}

func writeConfigFile(t *testing.T, path, authDir string) {
	t.Helper()
	content := `{}`
	if authDir != "" {
		content = `{"auth_dir":"` + filepath.ToSlash(authDir) + `"}`
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestLoadMigratesLegacyAuthDirs(t *testing.T) {
	setAuthDirGOOS(t, "windows")
	cases := []struct {
		name    string
		file    string
		oldDir  func() string
		useJSON bool
	}{
		{"program dir", "workbuddy-test.json", func() string { return "auths" }, false},
		{"user root", "workbuddy-prev.json", legacyUserAuthDir, true},
		{"nested user dir", "workbuddy-nested.json", legacyNestedAuthDir, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			isolateUserDirs(t, root)

			old := tc.oldDir()
			if old == "" {
				t.Skip("no user config dir on this platform")
			}
			if err := os.MkdirAll(old, 0o700); err != nil {
				t.Fatal(err)
			}
			oldFile := filepath.Join(old, tc.file)
			if err := os.WriteFile(oldFile, []byte(`{"uid":"test"}`), 0o600); err != nil {
				t.Fatal(err)
			}

			cfgAuthDir := ""
			if tc.useJSON {
				cfgAuthDir = old
			}
			cfgPath := filepath.Join(root, "config.json")
			writeConfigFile(t, cfgPath, cfgAuthDir)
			c, err := Load(cfgPath)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}

			want := defaultAuthDir()
			if c.AuthDir != want {
				t.Fatalf("auth_dir=%q want %q", c.AuthDir, want)
			}
			if _, err := os.Stat(filepath.Join(want, tc.file)); err != nil {
				t.Fatalf("legacy account was not migrated: %v", err)
			}
			if _, err := os.Stat(oldFile); err != nil {
				t.Fatalf("legacy original should be kept: %v", err)
			}
		})
	}
}

func TestLoadKeepsAuthDirWhenMigrationFails(t *testing.T) {
	setAuthDirGOOS(t, "windows")
	root := t.TempDir()
	deadRoot := filepath.Join(root, "not-a-dir")
	if err := os.WriteFile(deadRoot, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("APPDATA", deadRoot)
	t.Setenv("XDG_CONFIG_HOME", deadRoot)
	t.Setenv("HOME", deadRoot)
	t.Setenv("WB2A_AUTH_DIR", "")
	t.Setenv("WB2A_NO_AUTH_MIGRATION", "")
	t.Chdir(root)

	legacy := filepath.Join(root, "auths")
	if err := os.MkdirAll(legacy, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacy, "workbuddy-test.json"), []byte(`{"uid":"test"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(root, "config.json")
	writeConfigFile(t, cfgPath, "./auths")

	c, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.AuthDir != "./auths" {
		t.Fatalf("auth_dir=%q want ./auths after migration failure", c.AuthDir)
	}
}

func TestExplicitAuthDirIsNotOverridden(t *testing.T) {
	t.Setenv("WB2A_AUTH_DIR", "")
	dir := t.TempDir()
	custom := filepath.Join(dir, "custom-auths")
	cfgPath := filepath.Join(dir, "config.json")
	writeConfigFile(t, cfgPath, custom)

	c, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if filepath.ToSlash(c.AuthDir) != filepath.ToSlash(custom) {
		t.Fatalf("auth_dir=%q want %q", c.AuthDir, custom)
	}
}

// TestAuthDirStaysProgramDirOffWindows：容器 / systemd 部署升级后凭证目录不许搬家。
// 默认值、以及老配置里写死的 ./auths，都必须原地不动（只在 Windows 桌面包里迁移）。
func TestAuthDirStaysProgramDirOffWindows(t *testing.T) {
	root := t.TempDir()
	isolateUserDirs(t, root)
	setAuthDirGOOS(t, "linux")

	if got := defaultAuthDir(); got != legacyDefaultAuthDir {
		t.Fatalf("defaultAuthDir()=%q want %q", got, legacyDefaultAuthDir)
	}
	if err := os.MkdirAll("auths", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join("auths", "workbuddy-keep.json"), []byte(`{"uid":"keep"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(root, "config.json")
	writeConfigFile(t, cfgPath, "./auths")

	c, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if c.AuthDir != legacyDefaultAuthDir {
		t.Fatalf("auth_dir=%q want %q", c.AuthDir, legacyDefaultAuthDir)
	}
	if _, err := os.Stat(filepath.Join("auths", "workbuddy-keep.json")); err != nil {
		t.Fatalf("程序目录里的账号不该被搬走: %v", err)
	}
	if _, err := os.Stat(filepath.Join(workbuddyConfigDir(), "workbuddy-keep.json")); err == nil {
		t.Fatal("非 Windows 不该往用户配置目录复制凭证")
	}
}

// TestLegacyMigrationDoesNotResurrectRemovedAccount：迁移只跑一次（issue #336）。
//
// 旧目录原件按设计保留，判据又是「目标不存在就拷」，于是面板里删掉的号会在下次启动
// 被旧目录里那份重新拷回来。失败形态是「移除的账号过一会自己复活」。
func TestLegacyMigrationDoesNotResurrectRemovedAccount(t *testing.T) {
	setAuthDirGOOS(t, "windows")
	root := t.TempDir()
	isolateUserDirs(t, root)

	if err := os.MkdirAll(legacyDefaultAuthDir, 0o700); err != nil {
		t.Fatal(err)
	}
	oldFile := filepath.Join(legacyDefaultAuthDir, "workbuddy-336.json")
	if err := os.WriteFile(oldFile, []byte(`{"uid":"test"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(root, "config.json")
	writeConfigFile(t, cfgPath, "")

	if _, err := Load(cfgPath); err != nil {
		t.Fatalf("首次 Load: %v", err)
	}
	migrated := filepath.Join(defaultAuthDir(), "workbuddy-336.json")
	if _, err := os.Stat(migrated); err != nil {
		t.Fatalf("首次启动应把旧账号迁到新目录: %v", err)
	}
	// 面板「移除账号」= 删掉新目录里的凭证文件
	if err := os.Remove(migrated); err != nil {
		t.Fatal(err)
	}

	if _, err := Load(cfgPath); err != nil {
		t.Fatalf("第二次 Load: %v", err)
	}
	if _, err := os.Stat(migrated); err == nil {
		t.Fatal("第二次启动把删掉的账号从旧目录拷回来了（issue #336）")
	}
	if _, err := os.Stat(oldFile); err != nil {
		t.Fatalf("旧目录原件仍应保留: %v", err)
	}
}
