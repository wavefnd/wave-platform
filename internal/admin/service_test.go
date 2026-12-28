package admin

import (
	"encoding/xml"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/wavefnd/wave-platform/internal/account"
	"github.com/wavefnd/wave-platform/internal/audit"
	maildomain "github.com/wavefnd/wave-platform/internal/mail"
	"github.com/wavefnd/wave-platform/internal/permission"
	"github.com/wavefnd/wave-platform/internal/session"
	"github.com/wavefnd/wave-platform/internal/storage"
)

func TestSnapshotMailCountsIncludeOlderDeliveries(t *testing.T) {
	database, err := storage.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	service := NewService(database, nil, true, false)
	snapshot, err := service.Snapshot(t.Context(), "")
	if err != nil {
		t.Fatal(err)
	}
	if snapshot.Mail != (MailStatus{}) || len(snapshot.Deliveries) != 0 {
		t.Fatalf("empty mailbox: %+v, %d deliveries", snapshot.Mail, len(snapshot.Deliveries))
	}

	save := func(id, status string, second int64) {
		t.Helper()
		err := service.deliveries.UpsertDelivery(maildomain.Delivery{
			ID: id, MessageID: "message", Recipient: "member@wave.test",
			Status: status, CreatedAt: time.Unix(second, 0).UTC(),
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i <= 50; i++ {
		save(strconv.Itoa(i), "delivered", int64(i))
	}
	for _, tc := range []struct {
		status string
		want   MailStatus
	}{
		{"queued", MailStatus{Queued: 1, Delivered: 50}},
		{"delivering", MailStatus{Delivering: 1, Delivered: 50}},
		{"deferred", MailStatus{Deferred: 1, Delivered: 50}},
		{"failed", MailStatus{Failed: 1, Delivered: 50}},
		{"delivered", MailStatus{Delivered: 51}},
	} {
		save("old", tc.status, 0)
		snapshot, err := service.Snapshot(t.Context(), "")
		if err != nil {
			t.Fatal(err)
		}
		if snapshot.Mail != tc.want {
			t.Errorf("old %s delivery: got %+v, want %+v", tc.status, snapshot.Mail, tc.want)
		}
		if len(snapshot.Deliveries) != 50 {
			t.Fatalf("got %d recent deliveries, want 50", len(snapshot.Deliveries))
		}
		for i, delivery := range snapshot.Deliveries {
			if want := strconv.Itoa(50 - i); delivery.ID != want {
				t.Fatalf("delivery %d: got %q, want %q", i, delivery.ID, want)
			}
		}
	}
}

func TestSnapshotPropagatesMailDeliveryReadError(t *testing.T) {
	database, err := storage.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	key := storage.Key("mail", "delivery", "object", "broken")
	if err := database.Set(key, []byte("<")); err != nil {
		t.Fatal(err)
	}
	service := NewService(database, nil, true, false)
	_, err = service.Snapshot(t.Context(), "")
	var syntaxError *xml.SyntaxError
	if !errors.As(err, &syntaxError) {
		t.Fatalf("expected a delivery XML error, got %v", err)
	}
}

func TestAccountManagementProtectsOwnersAndWritesAuditLog(t *testing.T) {
	database, err := storage.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	now := time.Now().UTC().Truncate(time.Second)
	accounts := account.NewRepository(database)
	permissions := permission.NewRepository(database)
	for _, item := range []account.Account{
		{ID: "owner", Username: "owner", DisplayName: "Owner", Email: "owner@wave.test", Status: "active", CreatedAt: now, UpdatedAt: now},
		{ID: "admin", Username: "admin", DisplayName: "Admin", Email: "admin@wave.test", Status: "active", CreatedAt: now, UpdatedAt: now},
		{ID: "member", Username: "member", DisplayName: "Member", Email: "member@wave.test", Status: "active", CreatedAt: now, UpdatedAt: now},
	} {
		if err := accounts.Create(item); err != nil {
			t.Fatal(err)
		}
	}
	if err := permissions.Assign(permission.Assignment{AccountID: "owner", RoleID: "platform-owner", Scope: "platform"}); err != nil {
		t.Fatal(err)
	}
	if err := permissions.Assign(permission.Assignment{AccountID: "admin", RoleID: "platform-admin", Scope: "platform"}); err != nil {
		t.Fatal(err)
	}

	service := NewService(database, nil, true, false)
	service.now = func() time.Time { return now.Add(time.Hour) }
	if err := service.UpdateAccountStatus("admin", "owner", "suspended"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("administrator changing owner status: %v", err)
	}
	if err := service.UpdateAccountStatus("admin", "admin", "suspended"); !errors.Is(err, ErrSelfAction) {
		t.Fatalf("administrator changing own status: %v", err)
	}

	sessions := session.NewRepository(database)
	current := session.Session{ID: "session-member", AccountID: "member", CreatedAt: now, ExpiresAt: now.Add(24 * time.Hour)}
	if err := sessions.Put(current); err != nil {
		t.Fatal(err)
	}
	if err := service.UpdateAccountStatus("admin", "member", "suspended"); err != nil {
		t.Fatal(err)
	}
	member, err := accounts.Account("member")
	if err != nil {
		t.Fatal(err)
	}
	if member.Status != "suspended" || !member.UpdatedAt.Equal(now.Add(time.Hour)) {
		t.Fatalf("updated member = %#v", member)
	}
	if _, err := sessions.Session(current.ID); !errors.Is(err, storage.ErrNotFound) {
		t.Fatalf("suspended account session still exists: %v", err)
	}
	events, err := audit.NewRepository(database).Events(10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Action != "admin.account.suspended" || events[0].ActorID != "account/admin" {
		t.Fatalf("audit events = %#v", events)
	}
}

func TestOnlyOwnerCanChangeAdministratorRole(t *testing.T) {
	database, err := storage.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	now := time.Now().UTC()
	accounts := account.NewRepository(database)
	permissions := permission.NewRepository(database)
	for _, id := range []string{"owner", "admin", "member"} {
		if err := accounts.Create(account.Account{ID: id, Username: id, DisplayName: id, Email: id + "@wave.test", Status: "active", CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	_ = permissions.Assign(permission.Assignment{AccountID: "owner", RoleID: "platform-owner", Scope: "platform"})
	_ = permissions.Assign(permission.Assignment{AccountID: "admin", RoleID: "platform-admin", Scope: "platform"})
	service := NewService(database, nil, false, false)
	if err := service.UpdateAdministrator("admin", "member", true); !errors.Is(err, ErrForbidden) {
		t.Fatalf("administrator assigned role: %v", err)
	}
	if err := service.UpdateAdministrator("owner", "member", true); err != nil {
		t.Fatal(err)
	}
	assigned, err := permissions.HasRole("member", "platform-admin")
	if err != nil || !assigned {
		t.Fatalf("administrator role assigned=%v err=%v", assigned, err)
	}
	if err := service.UpdateAdministrator("owner", "member", false); err != nil {
		t.Fatal(err)
	}
	assigned, err = permissions.HasRole("member", "platform-admin")
	if err != nil || assigned {
		t.Fatalf("administrator role assigned=%v err=%v", assigned, err)
	}
	if err := service.UpdateAdministrator("owner", "owner", false); !errors.Is(err, ErrSelfAction) {
		t.Fatalf("owner changed own role: %v", err)
	}
}

func TestOnlyOwnerCanAssignSourceMaintainersIndependentlyFromAdministrators(t *testing.T) {
	database, err := storage.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	now := time.Now().UTC()
	accounts := account.NewRepository(database)
	permissions := permission.NewRepository(database)
	for _, id := range []string{"owner", "admin", "maintainer"} {
		if err := accounts.Create(account.Account{ID: id, Username: id, DisplayName: id, Email: id + "@wave.test", Status: "active", CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	_ = permissions.Assign(permission.Assignment{AccountID: "owner", RoleID: "platform-owner", Scope: "platform"})
	_ = permissions.Assign(permission.Assignment{AccountID: "admin", RoleID: "platform-admin", Scope: "platform"})
	service := NewService(database, nil, false, false)
	if err := service.UpdateSourceMaintainer("admin", "maintainer", true); !errors.Is(err, ErrForbidden) {
		t.Fatalf("administrator assigned source maintainer: %v", err)
	}
	if err := service.UpdateSourceMaintainer("owner", "maintainer", true); err != nil {
		t.Fatal(err)
	}
	assigned, err := permissions.HasRole("maintainer", "source-maintainer")
	admin, adminErr := permissions.HasRole("maintainer", "platform-admin")
	if err != nil || adminErr != nil || !assigned || admin {
		t.Fatalf("source maintainer assigned=%v administrator=%v errors=%v/%v", assigned, admin, err, adminErr)
	}
	if err := service.UpdateSourceMaintainer("owner", "maintainer", false); err != nil {
		t.Fatal(err)
	}
	assigned, err = permissions.HasRole("maintainer", "source-maintainer")
	if err != nil || assigned {
		t.Fatalf("source maintainer remained assigned=%v err=%v", assigned, err)
	}
	events, err := audit.NewRepository(database).Events(10)
	if err != nil || len(events) != 2 || events[0].Action != "admin.source-maintainer.remove" || events[1].Action != "admin.source-maintainer.assign" {
		t.Fatalf("audit events=%#v err=%v", events, err)
	}
}

func TestOnlyOwnerCanAssignRFCMaintainersIndependentlyFromAdministrators(t *testing.T) {
	database, err := storage.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	now := time.Now().UTC()
	accounts := account.NewRepository(database)
	permissions := permission.NewRepository(database)
	for _, id := range []string{"owner", "admin", "maintainer"} {
		if err := accounts.Create(account.Account{ID: id, Username: id, DisplayName: id, Email: id + "@wave.test", Status: "active", CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	_ = permissions.Assign(permission.Assignment{AccountID: "owner", RoleID: "platform-owner", Scope: "platform"})
	_ = permissions.Assign(permission.Assignment{AccountID: "admin", RoleID: "platform-admin", Scope: "platform"})
	service := NewService(database, nil, false, false)
	if err := service.UpdateRFCMaintainer("admin", "maintainer", true); !errors.Is(err, ErrForbidden) {
		t.Fatalf("administrator assigned RFC maintainer: %v", err)
	}
	if err := service.UpdateRFCMaintainer("owner", "maintainer", true); err != nil {
		t.Fatal(err)
	}
	assigned, err := permissions.HasRole("maintainer", "rfc-maintainer")
	admin, adminErr := permissions.HasRole("maintainer", "platform-admin")
	if err != nil || adminErr != nil || !assigned || admin {
		t.Fatalf("RFC maintainer assigned=%v administrator=%v errors=%v/%v", assigned, admin, err, adminErr)
	}
}

func TestLunaStevTimeZoneDefaultsToSeoulAndIsAudited(t *testing.T) {
	database, err := storage.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	service := NewService(database, nil, true, false)
	if value := service.LunaStevTimeZone(); value != "Asia/Seoul" {
		t.Fatalf("default time zone = %q", value)
	}
	if err := service.UpdateLunaStevTimeZone("owner", "America/New_York"); err != nil {
		t.Fatal(err)
	}
	if value := service.LunaStevTimeZone(); value != "America/New_York" {
		t.Fatalf("updated time zone = %q", value)
	}
	if err := service.UpdateLunaStevTimeZone("owner", "not/a-zone"); err == nil {
		t.Fatal("invalid time zone was accepted")
	}
	events, err := audit.NewRepository(database).Events(10)
	if err != nil || len(events) != 1 || events[0].Action != "admin.setting.update" {
		t.Fatalf("events=%#v err=%v", events, err)
	}
}
