package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// TestPostgresConcurrency_AdminDisableAndDemotionInvariant verifies that concurrent
// disable and demotion operations on PostgreSQL cannot leave zero enabled ADMINs.
func TestPostgresConcurrency_AdminDisableAndDemotionInvariant(t *testing.T) {
	s := getTestPostgresStore(t)
	ctx := context.Background()

	// Isolate the disposable PostgreSQL fixture so it contains exactly two enabled ADMINs.
	if _, err := s.db.ExecContext(ctx, "DELETE FROM staff_users"); err != nil {
		t.Fatalf("reset staff_users fixture: %v", err)
	}
	t.Cleanup(func() {
		_, _ = s.db.ExecContext(context.Background(), "DELETE FROM staff_users")
	})

	suffix := time.Now().UnixNano()
	adminA := fmt.Sprintf("pg-admin-a-%d", suffix)
	adminB := fmt.Sprintf("pg-admin-b-%d", suffix)

	if _, err := s.CreateStaffUser(ctx, adminA, "PgAdminStrongPass123!", StaffRoleAdmin); err != nil {
		t.Fatalf("CreateStaffUser adminA: %v", err)
	}
	if _, err := s.CreateStaffUser(ctx, adminB, "PgAdminStrongPass123!", StaffRoleAdmin); err != nil {
		t.Fatalf("CreateStaffUser adminB: %v", err)
	}

	var wg sync.WaitGroup
	var errDisable, errDemote error
	start := make(chan struct{})

	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		errDisable = s.SetStaffEnabled(ctx, adminA, false)
	}()
	go func() {
		defer wg.Done()
		<-start
		errDemote = s.UpdateStaffRole(ctx, adminB, StaffRoleAttendant)
	}()
	close(start)
	wg.Wait()

	disableOK := errDisable == nil && errors.Is(errDemote, ErrLastEnabledAdmin)
	demoteOK := errDemote == nil && errors.Is(errDisable, ErrLastEnabledAdmin)
	if !disableOK && !demoteOK {
		t.Fatalf("expected exactly one success and one ErrLastEnabledAdmin, got errDisable=%v errDemote=%v", errDisable, errDemote)
	}

	var enabledAdmins int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(1) FROM staff_users WHERE role = 'ADMIN' AND enabled = 1").Scan(&enabledAdmins); err != nil {
		t.Fatalf("count enabled admins: %v", err)
	}
	if enabledAdmins != 1 {
		t.Fatalf("invariant violated: enabledAdmins=%d (expected exactly 1)", enabledAdmins)
	}
}
