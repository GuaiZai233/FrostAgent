package qqextend

import (
	"reflect"
	"testing"
)

func TestTargetGroupsFailClosed(t *testing.T) {
	groups, err := ParseTargetGroups("42, 43;42\n44")
	if err != nil || !reflect.DeepEqual(groups, []string{"42", "43", "44"}) {
		t.Fatalf("groups=%v err=%v", groups, err)
	}
	for _, raw := range []string{"", "42x", "42,bad", "042", "0", "-1", "+42", "9223372036854775808", "group:42"} {
		if TargetAllowed(raw, "42") {
			t.Fatalf("invalid or empty configuration allowed a target: %q", raw)
		}
	}
	if !TargetAllowed("42,43", "42") || TargetAllowed("42,43", "4") {
		t.Fatal("target matching is not exact")
	}
}

func TestTargetUsersFailClosed(t *testing.T) {
	users, err := ParseTargetUsers("42, 43;42\n44")
	if err != nil || !reflect.DeepEqual(users, []string{"42", "43", "44"}) {
		t.Fatalf("users=%v err=%v", users, err)
	}
	for _, raw := range []string{"", "42x", "42,bad", "042", "0", "-1", "+42", "9223372036854775808", "user:42"} {
		if raw != "" {
			if _, err := ParseTargetUsers(raw); err == nil {
				t.Fatalf("accepted invalid users configuration: %q", raw)
			}
		}
		if TargetAllowed(raw, "42") {
			t.Fatalf("invalid or empty configuration allowed a target: %q", raw)
		}
	}
	if !TargetAllowed("42,43", "42") || TargetAllowed("42,43", "4") {
		t.Fatal("target matching is not exact")
	}
}

func TestTargetIDLabels(t *testing.T) {
	if _, err := ParseUserID("0"); err == nil || err.Error() != "目标用户 QQ 号必须为正整数" {
		t.Fatalf("ParseUserID error = %v", err)
	}
	if _, err := ParseGroupID("0"); err == nil || err.Error() != "目标群号必须为正整数" {
		t.Fatalf("ParseGroupID error = %v", err)
	}
}
