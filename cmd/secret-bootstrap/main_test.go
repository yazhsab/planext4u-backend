package main

import (
	"os"
	"reflect"
	"testing"
)

func TestFileSecretsOnlyAcceptsExplicitNonEmptyFileValues(t *testing.T) {
	values := fileSecrets([]string{"BOOKING_OTP_KEY_FILE_VALUE=synthetic-key", "DATABASE_URL=postgres://ignored", "lower_FILE_VALUE=ignored", "EMPTY_FILE_VALUE="})
	if !reflect.DeepEqual(values, map[string]string{"BOOKING_OTP_KEY_FILE_VALUE": "synthetic-key"}) {
		t.Fatalf("secrets=%#v", values)
	}
}

func TestMediaWorkspaceIsFixedAndOwnedBeforePrivilegeDrop(t *testing.T) {
	var created, owned string
	create := func(path string, mode os.FileMode) error {
		if mode != 0o700 {
			t.Fatalf("unsafe media workspace mode %o", mode)
		}
		created = path
		return nil
	}
	chown := func(path string, uid, gid int) error {
		if uid != 65532 || gid != 65532 {
			t.Fatal("workspace not assigned to service identity")
		}
		owned = path
		return nil
	}
	if err := prepareMediaWorkspace([]string{"SERVICE_NAME=planext4u-media", "TMPDIR=" + mediaWorkspace}, create, chown); err != nil || created != mediaWorkspace || owned != mediaWorkspace {
		t.Fatalf("workspace %s %s %v", created, owned, err)
	}
	created, owned = "", ""
	if err := prepareMediaWorkspace([]string{"SERVICE_NAME=planext4u-media", "TMPDIR=/run/planext4u-secrets"}, create, chown); err == nil || created != "" || owned != "" {
		t.Fatal("arbitrary ownership target accepted")
	}
	if err := prepareMediaWorkspace([]string{"SERVICE_NAME=planext4u-transaction", "TMPDIR=/tmp"}, create, chown); err != nil || created != "" || owned != "" {
		t.Fatal("unrelated service workspace modified")
	}
}

func TestRunMaterializesSecretWithRestrictedModeAndExecutesService(t *testing.T) {
	var target, contents string
	var mode os.FileMode
	set := map[string]string{}
	unset := ""
	executed := ""
	arguments := []string{}
	chowned := []string{}
	dropped := []string{}
	err := run([]string{"secret-bootstrap", "/migrate", "-service", "all"}, []string{"BOOKING_OTP_KEY_FILE_VALUE=synthetic-key"}, func(key, value string) error {
		set[key] = value
		return nil
	}, func(key string) error {
		unset = key
		return nil
	}, func(path string, permission os.FileMode) error {
		if path != secretDirectory || permission != 0o700 {
			t.Fatalf("directory=%s mode=%o", path, permission)
		}
		return nil
	}, func(path string, data []byte, permission os.FileMode) error {
		target, contents, mode = path, string(data), permission
		return nil
	}, func(path string, uid, gid int) error {
		if uid != 65532 || gid != 65532 {
			t.Fatalf("ownership=%d:%d", uid, gid)
		}
		chowned = append(chowned, path)
		return nil
	}, func(groups []int) error {
		if len(groups) != 0 {
			t.Fatalf("supplementary groups=%v", groups)
		}
		dropped = append(dropped, "groups")
		return nil
	}, func(gid int) error {
		if gid != 65532 {
			t.Fatalf("gid=%d", gid)
		}
		dropped = append(dropped, "gid")
		return nil
	}, func(uid int) error {
		if uid != 65532 {
			t.Fatalf("uid=%d", uid)
		}
		dropped = append(dropped, "uid")
		return nil
	}, func(path string, args []string, _ []string) error {
		executed = path
		arguments = append([]string(nil), args...)
		return nil
	})
	if err != nil || executed != "/migrate" || !reflect.DeepEqual(arguments, []string{"/migrate", "-service", "all"}) || !reflect.DeepEqual(chowned, []string{secretDirectory, target}) || !reflect.DeepEqual(dropped, []string{"groups", "gid", "uid"}) || target == "" || contents != "synthetic-key" || mode != 0o600 || unset != "BOOKING_OTP_KEY_FILE_VALUE" || set["BOOKING_OTP_KEY_FILE"] != target {
		t.Fatalf("err=%v executed=%s args=%#v chowned=%#v dropped=%#v target=%s contents=%s mode=%o unset=%s set=%#v", err, executed, arguments, chowned, dropped, target, contents, mode, unset, set)
	}
}
