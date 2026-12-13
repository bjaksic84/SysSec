// Signed-in pages only. When the browser shows this page from its
// back/forward cache, for example on Back after signing out, ask the server
// again: a signed-out browser then gets the login page instead of a stored
// copy of the signed-in one (D-059). Safari kept the copy despite no-store.
window.addEventListener("pageshow", function (event) {
  if (event.persisted) {
    window.location.reload();
  }
});
