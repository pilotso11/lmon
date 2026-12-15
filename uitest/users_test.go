package uitest

import (
	"context"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"lmon/auth"
	"lmon/web"
)

func TestUsersCardCRUDViaUI(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	s, _ := web.StartTestServer(ctx, t, "")
	store, err := auth.NewStore(filepath.Join(t.TempDir(), "users.json"), "admin@example.com")
	require.NoError(t, err)
	s.SetAuth(store)
	s.Start(ctx)

	browser := getBrowser(t)
	defer closeBrowser(browser)
	page, err := browser.Page(proto.TargetCreateTarget{})
	require.NoError(t, err, "new page")
	defer closePage(page)
	cleanup, err := page.SetExtraHeaders([]string{auth.HeaderEmail, "admin@example.com"})
	require.NoError(t, err, "set identity header")
	defer cleanup()
	err = page.Navigate(s.ServerUrl + "/config")
	requireNoErrorWithScreenshot(t, page, err, "open config")

	// Add a viewer.
	_, err = page.Timeout(2 * time.Second).Element(`#add-user-form`)
	requireNoErrorWithScreenshot(t, page, err, "find add-user form")
	emailEl, err := page.Element(`#user-email`)
	requireNoErrorWithScreenshot(t, page, err, "find email input")
	requireNoErrorWithScreenshot(t, page, emailEl.Input("viewer@example.com"), "type email")
	btn, err := page.Element(`#add-user-form button[type="submit"]`)
	requireNoErrorWithScreenshot(t, page, err, "find add button")
	requireNoErrorWithScreenshot(t, page, btn.Click(proto.InputMouseButtonLeft, 1), "click add")

	assert.Eventually(t, func() bool {
		role, ok := store.Lookup("viewer@example.com")
		return ok && role == auth.RoleView
	}, 3*time.Second, 50*time.Millisecond, "viewer added")

	// Promote to admin.
	var sel *rod.Element
	assert.Eventually(t, func() bool {
		sel, err = page.Element(`tr[data-email="viewer@example.com"] select.user-role-select`)
		return err == nil
	}, 3*time.Second, 50*time.Millisecond, "row rendered")
	require.NotNil(t, sel)
	requireNoErrorWithScreenshot(t, page, sel.Select([]string{"admin"}, true, rod.SelectorTypeText), "choose admin")
	assert.Eventually(t, func() bool {
		role, _ := store.Lookup("viewer@example.com")
		return role == auth.RoleAdmin
	}, 3*time.Second, 50*time.Millisecond, "role changed")

	// Delete, accepting the confirm dialog.
	wait, handle := page.HandleDialog()
	del, err := page.Element(`tr[data-email="viewer@example.com"] button.user-delete-btn`)
	requireNoErrorWithScreenshot(t, page, err, "find delete")
	go func() {
		wait()
		_ = handle(&proto.PageHandleJavaScriptDialog{Accept: true})
	}()
	requireNoErrorWithScreenshot(t, page, del.Click(proto.InputMouseButtonLeft, 1), "click delete")
	assert.Eventually(t, func() bool {
		_, ok := store.Lookup("viewer@example.com")
		return !ok
	}, 3*time.Second, 50*time.Millisecond, "viewer deleted")
}

func TestViewerHasNoSettingsLink(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	s, _ := web.StartTestServer(ctx, t, "")
	store, err := auth.NewStore(filepath.Join(t.TempDir(), "users.json"), "admin@example.com")
	require.NoError(t, err)
	require.NoError(t, store.Create("viewer@example.com", auth.RoleView))
	s.SetAuth(store)
	s.Start(ctx)

	browser := getBrowser(t)
	defer closeBrowser(browser)
	page, err := browser.Page(proto.TargetCreateTarget{})
	require.NoError(t, err, "new page")
	defer closePage(page)
	cleanup, err := page.SetExtraHeaders([]string{auth.HeaderEmail, "viewer@example.com"})
	require.NoError(t, err, "set identity header")
	defer cleanup()
	requireNoErrorWithScreenshot(t, page, page.Navigate(s.ServerUrl), "open dashboard")
	requireNoErrorWithScreenshot(t, page, page.WaitLoad(), "wait load")

	has, _, err := page.Has(`a.nav-link[href="/config"]`)
	requireNoErrorWithScreenshot(t, page, err, "look for config link")
	assert.False(t, has, "viewer must not see the Configuration link")

	user, err := page.Element(`#signed-in-user`)
	requireNoErrorWithScreenshot(t, page, err, "find signed-in user")
	text, err := user.Text()
	requireNoErrorWithScreenshot(t, page, err, "read signed-in user")
	assert.Equal(t, "viewer@example.com (view)", text)
}

// openConfigAs starts a server with logins on, adds the given file users, and
// opens /config signed in as email.
func openConfigAs(t *testing.T, ctx context.Context, email string, users map[string]auth.Role) (*rod.Page, *auth.Store) {
	t.Helper()
	s, _ := web.StartTestServer(ctx, t, "")
	store, err := auth.NewStore(filepath.Join(t.TempDir(), "users.json"), "admin@example.com")
	require.NoError(t, err)
	for u, role := range users {
		require.NoError(t, store.Create(u, role))
	}
	s.SetAuth(store)
	s.Start(ctx)

	browser := getBrowser(t)
	t.Cleanup(func() { closeBrowser(browser) })
	page, err := browser.Page(proto.TargetCreateTarget{})
	require.NoError(t, err, "new page")
	t.Cleanup(func() { closePage(page) })
	cleanup, err := page.SetExtraHeaders([]string{auth.HeaderEmail, email})
	require.NoError(t, err, "set identity header")
	t.Cleanup(cleanup)
	requireNoErrorWithScreenshot(t, page, page.Navigate(s.ServerUrl+"/config"), "open config")
	_, err = page.Timeout(3 * time.Second).Element(`tr[data-email="` + email + `"] button.user-delete-btn`)
	requireNoErrorWithScreenshot(t, page, err, "own row rendered")
	return page, store
}

// leftConfig reports whether the page has navigated away from /config.
func leftConfig(page *rod.Page) bool {
	info, err := page.Info()
	if err != nil {
		return false
	}
	u, err := url.Parse(info.URL)
	return err == nil && u.Path != "/config"
}

func TestDeletingYourselfLeavesSettings(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	page, store := openConfigAs(t, ctx, "boss@example.com", map[string]auth.Role{"boss@example.com": auth.RoleAdmin})

	wait, handle := page.HandleDialog()
	go func() {
		wait()
		_ = handle(&proto.PageHandleJavaScriptDialog{Accept: true})
	}()
	del, err := page.Element(`tr[data-email="boss@example.com"] button.user-delete-btn`)
	requireNoErrorWithScreenshot(t, page, err, "find own delete")
	requireNoErrorWithScreenshot(t, page, del.Click(proto.InputMouseButtonLeft, 1), "click own delete")

	assert.Eventually(t, func() bool {
		_, ok := store.Lookup("boss@example.com")
		return !ok
	}, 3*time.Second, 50*time.Millisecond, "own user deleted")
	assert.Eventually(t, func() bool { return leftConfig(page) }, 3*time.Second, 50*time.Millisecond, "left /config")
}

func TestDemotingYourselfLeavesSettings(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	page, store := openConfigAs(t, ctx, "boss@example.com", map[string]auth.Role{"boss@example.com": auth.RoleAdmin})

	sel, err := page.Element(`tr[data-email="boss@example.com"] select.user-role-select`)
	requireNoErrorWithScreenshot(t, page, err, "find own role select")
	requireNoErrorWithScreenshot(t, page, sel.Select([]string{"view"}, true, rod.SelectorTypeText), "choose view")

	assert.Eventually(t, func() bool {
		role, _ := store.Lookup("boss@example.com")
		return role == auth.RoleView
	}, 3*time.Second, 50*time.Millisecond, "own role changed")
	assert.Eventually(t, func() bool { return leftConfig(page) }, 3*time.Second, 50*time.Millisecond, "left /config")
	requireNoErrorWithScreenshot(t, page, page.WaitLoad(), "wait for dashboard")
	_, err = page.Timeout(3 * time.Second).Element(`#signed-in-user`)
	requireNoErrorWithScreenshot(t, page, err, "dashboard nav rendered")
	has, _, err := page.Has(`a.nav-link[href="/config"]`)
	requireNoErrorWithScreenshot(t, page, err, "look for config link")
	assert.False(t, has, "a viewer has no Configuration link")
}
