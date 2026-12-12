package store_test

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
	"time"

	"github.com/wax0629/eri/internal/testkit"
	"github.com/wax0629/eri/pkg/core/model"
	"github.com/wax0629/eri/pkg/core/store"
)

func TestStoreKeysetPaginationProjectsAndSessions(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "state.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	// Empty lists return non-nil slices and clean cursor metadata.
	emptyPrj, err := st.ListProjectsPage(ctx, store.PageParams{})
	if err != nil || emptyPrj.Items == nil || len(emptyPrj.Items) != 0 || emptyPrj.HasMore || emptyPrj.NextMarker != "" {
		t.Fatalf("empty ListProjectsPage = (%+v, %v)", emptyPrj, err)
	}
	emptySess, err := st.ListSessionsPage(ctx, store.ListSessionsFilter{}, store.PageParams{})
	if err != nil || emptySess.Items == nil || len(emptySess.Items) != 0 || emptySess.HasMore || emptySess.NextMarker != "" {
		t.Fatalf("empty ListSessionsPage = (%+v, %v)", emptySess, err)
	}

	// Out-of-range limits fail with ErrInvalidInput.
	for _, badLimit := range []int{-1, store.MaxPageLimit + 1} {
		if _, err := st.ListProjectsPage(ctx, store.PageParams{Limit: badLimit}); !errors.Is(err, store.ErrInvalidInput) {
			t.Fatalf("ListProjectsPage(limit=%d) err = %v, want ErrInvalidInput", badLimit, err)
		}
		if _, err := st.ListSessionsPage(ctx, store.ListSessionsFilter{}, store.PageParams{Limit: badLimit}); !errors.Is(err, store.ErrInvalidInput) {
			t.Fatalf("ListSessionsPage(limit=%d) err = %v, want ErrInvalidInput", badLimit, err)
		}
	}

	// Seed 5 projects with tied created_at on prjB/prjA to verify (created_at ASC, id ASC) keyset order.
	prjB := "prj_00000000000000000000000b"
	prjA := "prj_00000000000000000000000a"
	var seededPrjIDs []string
	for _, spec := range []store.Project{
		{Name: "P0"},
		{ID: prjB, Name: "P_B"},
		{ID: prjA, Name: "P_A"},
		{Name: "P3"},
		{Name: "P4"},
	} {
		p, err := st.CreateProject(ctx, spec)
		if err != nil {
			t.Fatalf("CreateProject(%s): %v", spec.Name, err)
		}
		seededPrjIDs = append(seededPrjIDs, p.ID)
	}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	prjOffsets := []time.Duration{0, time.Second, time.Second, 2 * time.Second, 3 * time.Second}
	for i, id := range seededPrjIDs {
		ts := base.Add(prjOffsets[i]).Format("2006-01-02T15:04:05.000000000Z")
		if _, err := st.DB().ExecContext(ctx, `UPDATE projects SET created_at = ? WHERE id = ?`, ts, id); err != nil {
			t.Fatalf("pin project created_at[%d]: %v", i, err)
		}
	}
	wantPrjIDs := []string{seededPrjIDs[0], prjA, prjB, seededPrjIDs[3], seededPrjIDs[4]}

	var gotPrjIDs []string
	marker := ""
	for {
		page, err := st.ListProjectsPage(ctx, store.PageParams{Marker: marker, Limit: 2})
		if err != nil {
			t.Fatalf("ListProjectsPage(marker=%q): %v", marker, err)
		}
		for _, item := range page.Items {
			gotPrjIDs = append(gotPrjIDs, item.ID)
		}
		if !page.HasMore {
			if page.NextMarker != "" {
				t.Fatalf("final project page NextMarker = %q, want empty", page.NextMarker)
			}
			break
		}
		marker = page.NextMarker
	}
	if !reflect.DeepEqual(gotPrjIDs, wantPrjIDs) {
		t.Fatalf("ListProjectsPage walked %v, want %v", gotPrjIDs, wantPrjIDs)
	}
	tailPrj, err := st.ListProjectsPage(ctx, store.PageParams{Marker: wantPrjIDs[len(wantPrjIDs)-1], Limit: 2})
	if err != nil || tailPrj.Items == nil || len(tailPrj.Items) != 0 || tailPrj.HasMore {
		t.Fatalf("tail ListProjectsPage = (%+v, %v), want empty non-nil page", tailPrj, err)
	}
	if _, err := st.ListProjectsPage(ctx, store.PageParams{Marker: "prj_missing", Limit: 2}); !errors.Is(err, store.ErrInvalidMarker) || !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("missing project marker err = %v, want ErrInvalidMarker/ErrInvalidInput", err)
	}

	// Seed sessions in prjA (3 active with tied updated_at + 1 archived) and prjB (1 active).
	sesLow := "ses_000000000000000000000001"
	sesHigh := "ses_000000000000000000000002"
	sesNewest, err := st.CreateSession(ctx, store.Session{ProjectID: prjA, Title: "Newest"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateSession(ctx, store.Session{ID: sesLow, ProjectID: prjA, Title: "TiedLow"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateSession(ctx, store.Session{ID: sesHigh, ProjectID: prjA, Title: "TiedHigh"}); err != nil {
		t.Fatal(err)
	}
	archAt := base.Add(10 * time.Second)
	sesArch, err := st.CreateSession(ctx, store.Session{ProjectID: prjA, Title: "Archived", ArchivedAt: &archAt})
	if err != nil {
		t.Fatal(err)
	}
	sesOther, err := st.CreateSession(ctx, store.Session{ProjectID: prjB, Title: "OtherProject"})
	if err != nil {
		t.Fatal(err)
	}

	// Pin updated_at so order is [sesArch (when included), sesNewest, sesHigh, sesLow].
	for id, off := range map[string]time.Duration{
		sesArch.ID:   4 * time.Second,
		sesNewest.ID: 3 * time.Second,
		sesHigh:      2 * time.Second,
		sesLow:       2 * time.Second,
	} {
		ts := base.Add(off).Format("2006-01-02T15:04:05.000000000Z")
		if _, err := st.DB().ExecContext(ctx, `UPDATE sessions SET updated_at = ? WHERE id = ?`, ts, id); err != nil {
			t.Fatal(err)
		}
	}

	var gotActiveIDs []string
	marker = ""
	for {
		page, err := st.ListSessionsPage(ctx, store.ListSessionsFilter{ProjectID: prjA}, store.PageParams{Marker: marker, Limit: 2})
		if err != nil {
			t.Fatalf("ListSessionsPage(marker=%q): %v", marker, err)
		}
		for _, item := range page.Items {
			gotActiveIDs = append(gotActiveIDs, item.ID)
		}
		if !page.HasMore {
			break
		}
		marker = page.NextMarker
	}
	if want := []string{sesNewest.ID, sesHigh, sesLow}; !reflect.DeepEqual(gotActiveIDs, want) {
		t.Fatalf("ListSessionsPage active walked %v, want %v", gotActiveIDs, want)
	}

	// Marker must exist within the active filter scope.
	for _, badMarker := range []string{"ses_missing", sesOther.ID, sesArch.ID} {
		_, err := st.ListSessionsPage(ctx, store.ListSessionsFilter{ProjectID: prjA}, store.PageParams{Marker: badMarker, Limit: 2})
		if !errors.Is(err, store.ErrInvalidMarker) || !errors.Is(err, store.ErrInvalidInput) {
			t.Fatalf("ListSessionsPage(marker=%q) err = %v, want ErrInvalidMarker/ErrInvalidInput", badMarker, err)
		}
	}

	// Including archived sessions makes sesArch a valid marker at the head of the list.
	afterArch, err := st.ListSessionsPage(ctx, store.ListSessionsFilter{ProjectID: prjA, IncludeArchived: true}, store.PageParams{Marker: sesArch.ID, Limit: 10})
	if err != nil || len(afterArch.Items) != 3 || afterArch.Items[0].ID != sesNewest.ID {
		t.Fatalf("ListSessionsPage(includeArchived, marker=archived) = (%+v, %v)", afterArch, err)
	}

	// OpenReadOnly supports all keyset pagination queries.
	ro, err := store.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	t.Cleanup(func() { _ = ro.Close() })
	roPrj, err := ro.ListProjectsPage(ctx, store.PageParams{Limit: 3})
	if err != nil || len(roPrj.Items) != 3 || !roPrj.HasMore {
		t.Fatalf("OpenReadOnly ListProjectsPage = (%+v, %v)", roPrj, err)
	}
	roSess, err := ro.ListSessionsPage(ctx, store.ListSessionsFilter{ProjectID: prjA}, store.PageParams{Limit: 2})
	if err != nil || len(roSess.Items) != 2 || !roSess.HasMore {
		t.Fatalf("OpenReadOnly ListSessionsPage = (%+v, %v)", roSess, err)
	}

	// Closed store rejects pagination queries with ErrClosed.
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ListProjectsPage(ctx, store.PageParams{}); !errors.Is(err, store.ErrClosed) {
		t.Fatalf("closed ListProjectsPage err = %v, want ErrClosed", err)
	}
	if _, err := st.ListSessionsPage(ctx, store.ListSessionsFilter{}, store.PageParams{}); !errors.Is(err, store.ErrClosed) {
		t.Fatalf("closed ListSessionsPage err = %v, want ErrClosed", err)
	}
}

func TestStoreKeysetPaginationMessagesAndMarkers(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "state.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if _, err := st.ListMessagesPage(ctx, "", store.PageParams{}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("empty sessionID err = %v, want ErrInvalidInput", err)
	}
	if _, err := st.ListMessagesPage(ctx, "ses_missing", store.PageParams{Marker: "bad"}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing sessionID err = %v, want ErrNotFound", err)
	}

	_, sess := seedProjectSession(t, st)
	otherSess, err := st.CreateSession(ctx, store.Session{Title: "Other"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ListMessagesPage(ctx, sess.ID, store.PageParams{Limit: -1}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("negative limit err = %v, want ErrInvalidInput", err)
	}
	if _, err := st.ListMessagesPage(ctx, sess.ID, store.PageParams{Limit: store.MaxPageLimit + 1}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("over-max limit err = %v, want ErrInvalidInput", err)
	}

	emptyMsgs, err := st.ListMessagesPage(ctx, sess.ID, store.PageParams{})
	if err != nil || emptyMsgs.Items == nil || len(emptyMsgs.Items) != 0 || emptyMsgs.HasMore || emptyMsgs.NextMarker != "" {
		t.Fatalf("empty ListMessagesPage = (%+v, %v)", emptyMsgs, err)
	}

	// Append 55 messages to test DefaultPageLimit=50 splitting and multi-page seq walk.
	const totalMsgs = 55
	for i := range totalMsgs {
		if _, err := st.AppendMessage(ctx, store.StoredMessage{
			SessionID: sess.ID,
			Role:      model.RoleUser,
			Content:   []model.ContentBlock{testkit.TextBlock("msg-" + strconv.Itoa(i+1))},
		}); err != nil {
			t.Fatalf("AppendMessage[%d]: %v", i, err)
		}
	}
	if _, err := st.AppendMessage(ctx, store.StoredMessage{
		SessionID: otherSess.ID,
		Role:      model.RoleUser,
		Content:   []model.ContentBlock{testkit.TextBlock("only-one")},
	}); err != nil {
		t.Fatal(err)
	}

	// Default Limit=0 uses DefaultPageLimit (50) on first page and leaves 5 on page 2.
	p1, err := st.ListMessagesPage(ctx, sess.ID, store.PageParams{})
	if err != nil || len(p1.Items) != store.DefaultPageLimit || !p1.HasMore || p1.NextMarker != "50" {
		t.Fatalf("default page 1 = (len=%d, hasMore=%v, next=%q, err=%v)", len(p1.Items), p1.HasMore, p1.NextMarker, err)
	}
	p2, err := st.ListMessagesPage(ctx, sess.ID, store.PageParams{Marker: p1.NextMarker})
	if err != nil || len(p2.Items) != 5 || p2.HasMore || p2.NextMarker != "" {
		t.Fatalf("default page 2 = (len=%d, hasMore=%v, next=%q, err=%v)", len(p2.Items), p2.HasMore, p2.NextMarker, err)
	}
	for i := range p1.Items {
		if p1.Items[i].Seq != int64(i+1) {
			t.Fatalf("p1[%d].Seq = %d, want %d", i, p1.Items[i].Seq, i+1)
		}
	}
	for i := range p2.Items {
		if p2.Items[i].Seq != int64(store.DefaultPageLimit+i+1) {
			t.Fatalf("p2[%d].Seq = %d, want %d", i, p2.Items[i].Seq, store.DefaultPageLimit+i+1)
		}
	}

	// Tail marker returns empty non-nil page.
	tail, err := st.ListMessagesPage(ctx, sess.ID, store.PageParams{Marker: "55", Limit: 10})
	if err != nil || tail.Items == nil || len(tail.Items) != 0 || tail.HasMore || tail.NextMarker != "" {
		t.Fatalf("tail ListMessagesPage = (%+v, %v)", tail, err)
	}

	// Invalid, non-canonical, and out-of-range markers fail with ErrInvalidMarker / ErrInvalidInput.
	for _, badMarker := range []string{"0", "-1", "01", "+1", " 1", "1 ", "abc", "56", "9223372036854775808"} {
		if _, err := st.ListMessagesPage(ctx, sess.ID, store.PageParams{Marker: badMarker}); !errors.Is(err, store.ErrInvalidMarker) || !errors.Is(err, store.ErrInvalidInput) {
			t.Fatalf("ListMessagesPage(marker=%q) err = %v, want ErrInvalidMarker/ErrInvalidInput", badMarker, err)
		}
	}
	// Marker belonging to another session's seq range fails when absent in target session.
	if _, err := st.ListMessagesPage(ctx, otherSess.ID, store.PageParams{Marker: "2"}); !errors.Is(err, store.ErrInvalidMarker) {
		t.Fatalf("cross-session seq marker err = %v, want ErrInvalidMarker", err)
	}

	// OpenReadOnly supports ListMessagesPage.
	ro, err := store.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	t.Cleanup(func() { _ = ro.Close() })
	roMsgs, err := ro.ListMessagesPage(ctx, sess.ID, store.PageParams{Marker: "53", Limit: 10})
	if err != nil || len(roMsgs.Items) != 2 || roMsgs.Items[0].Seq != 54 || roMsgs.Items[1].Seq != 55 {
		t.Fatalf("OpenReadOnly ListMessagesPage = (%+v, %v)", roMsgs, err)
	}

	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ListMessagesPage(ctx, sess.ID, store.PageParams{}); !errors.Is(err, store.ErrClosed) {
		t.Fatalf("closed ListMessagesPage err = %v, want ErrClosed", err)
	}
}

func TestStoreKeysetPaginationRunsAndMarkers(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "state.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	if _, err := st.ListRunsPage(ctx, "", store.PageParams{}); !errors.Is(err, store.ErrInvalidInput) {
		t.Fatalf("empty sessionID err = %v, want ErrInvalidInput", err)
	}
	if _, err := st.ListRunsPage(ctx, "ses_missing", store.PageParams{Marker: "run_missing"}); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing sessionID err = %v, want ErrNotFound", err)
	}

	_, sess := seedProjectSession(t, st)
	otherSess, err := st.CreateSession(ctx, store.Session{Title: "OtherRuns"})
	if err != nil {
		t.Fatal(err)
	}

	for _, badLimit := range []int{-1, store.MaxPageLimit + 1} {
		if _, err := st.ListRunsPage(ctx, sess.ID, store.PageParams{Limit: badLimit}); !errors.Is(err, store.ErrInvalidInput) {
			t.Fatalf("ListRunsPage(limit=%d) err = %v, want ErrInvalidInput", badLimit, err)
		}
	}

	emptyRuns, err := st.ListRunsPage(ctx, sess.ID, store.PageParams{})
	if err != nil || emptyRuns.Items == nil || len(emptyRuns.Items) != 0 || emptyRuns.HasMore || emptyRuns.NextMarker != "" {
		t.Fatalf("empty ListRunsPage = (%+v, %v)", emptyRuns, err)
	}

	// Seed 5 runs in sess with tied created_at on runLow/runHigh to verify (created_at DESC, id DESC) keyset order.
	runLow := "run_000000000000000000000001"
	runHigh := "run_000000000000000000000002"
	rOldest, err := st.CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusQueued})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateRun(ctx, store.Run{ID: runLow, SessionID: sess.ID, Status: store.RunStatusQueued}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateRun(ctx, store.Run{ID: runHigh, SessionID: sess.ID, Status: store.RunStatusQueued}); err != nil {
		t.Fatal(err)
	}
	rMid, err := st.CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusQueued})
	if err != nil {
		t.Fatal(err)
	}
	rNewest, err := st.CreateRun(ctx, store.Run{SessionID: sess.ID, Status: store.RunStatusQueued})
	if err != nil {
		t.Fatal(err)
	}
	otherRun, err := st.CreateRun(ctx, store.Run{SessionID: otherSess.ID, Status: store.RunStatusQueued})
	if err != nil {
		t.Fatal(err)
	}

	base := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	for id, off := range map[string]time.Duration{
		rOldest.ID: 0,
		runLow:     time.Second,
		runHigh:    time.Second,
		rMid.ID:    2 * time.Second,
		rNewest.ID: 3 * time.Second,
	} {
		ts := base.Add(off).Format("2006-01-02T15:04:05.000000000Z")
		if _, err := st.DB().ExecContext(ctx, `UPDATE runs SET created_at = ? WHERE id = ?`, ts, id); err != nil {
			t.Fatalf("pin run created_at(%s): %v", id, err)
		}
	}

	wantOrder := []string{rNewest.ID, rMid.ID, runHigh, runLow, rOldest.ID}
	var gotOrder []string
	marker := ""
	for {
		page, err := st.ListRunsPage(ctx, sess.ID, store.PageParams{Marker: marker, Limit: 2})
		if err != nil {
			t.Fatalf("ListRunsPage(marker=%q): %v", marker, err)
		}
		for _, item := range page.Items {
			gotOrder = append(gotOrder, item.ID)
		}
		if !page.HasMore {
			if page.NextMarker != "" {
				t.Fatalf("final run page NextMarker = %q, want empty", page.NextMarker)
			}
			break
		}
		marker = page.NextMarker
	}
	if !reflect.DeepEqual(gotOrder, wantOrder) {
		t.Fatalf("ListRunsPage walked %v, want %v", gotOrder, wantOrder)
	}

	tied, err := st.ListRunsPage(ctx, sess.ID, store.PageParams{Marker: runHigh, Limit: 2})
	if err != nil || len(tied.Items) != 2 || tied.Items[0].ID != runLow || tied.Items[1].ID != rOldest.ID || tied.HasMore || tied.NextMarker != "" {
		t.Fatalf("page after tied marker = (%+v, %v), want runLow then oldest", tied, err)
	}

	tail, err := st.ListRunsPage(ctx, sess.ID, store.PageParams{Marker: rOldest.ID, Limit: 2})
	if err != nil || tail.Items == nil || len(tail.Items) != 0 || tail.HasMore || tail.NextMarker != "" {
		t.Fatalf("tail ListRunsPage = (%+v, %v), want empty non-nil page", tail, err)
	}

	for _, badMarker := range []string{"run_missing", otherRun.ID} {
		if _, err := st.ListRunsPage(ctx, sess.ID, store.PageParams{Marker: badMarker}); !errors.Is(err, store.ErrInvalidMarker) || !errors.Is(err, store.ErrInvalidInput) {
			t.Fatalf("ListRunsPage(marker=%q) err = %v, want ErrInvalidMarker/ErrInvalidInput", badMarker, err)
		}
	}

	ro, err := store.OpenReadOnly(dbPath)
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	t.Cleanup(func() { _ = ro.Close() })
	roPage, err := ro.ListRunsPage(ctx, sess.ID, store.PageParams{Marker: rMid.ID, Limit: 2})
	if err != nil || len(roPage.Items) != 2 || roPage.Items[0].ID != runHigh || roPage.Items[1].ID != runLow || !roPage.HasMore {
		t.Fatalf("OpenReadOnly ListRunsPage = (%+v, %v)", roPage, err)
	}

	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ListRunsPage(ctx, sess.ID, store.PageParams{}); !errors.Is(err, store.ErrClosed) {
		t.Fatalf("closed ListRunsPage err = %v, want ErrClosed", err)
	}
}
