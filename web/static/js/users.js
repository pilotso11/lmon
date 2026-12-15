/**
 * lmon users.js
 * The Users card on the settings page: list, add, change role, delete.
 */

import { showToast, fetchJson, handleFetchError } from "./utils.js";

const api = (email) => `/api/users/${encodeURIComponent(email)}`;

function userRow(user) {
  const tr = document.createElement("tr");
  tr.dataset.email = user.email;

  const email = document.createElement("td");
  email.textContent = user.email;

  const roleCell = document.createElement("td");
  const select = document.createElement("select");
  select.className = "form-select form-select-sm user-role-select";
  select.setAttribute("aria-label", `Role for ${user.email}`);
  for (const role of ["view", "admin"]) {
    const opt = document.createElement("option");
    opt.value = role;
    opt.textContent = role;
    opt.selected = role === user.role;
    select.appendChild(opt);
  }
  select.addEventListener("change", async () => {
    try {
      await fetchJson(api(user.email), {
        method: "PUT",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ role: select.value }),
      });
      const me = document.getElementById("users-card-body").dataset.currentUser;
      if (user.email === me && select.value !== "admin") {
        // You just removed your own admin role: settings are no longer yours.
        window.location.href = "/";
        return;
      }
      showToast("Saved", `${user.email} is now ${select.value}`);
    } catch (e) {
      handleFetchError(e, "Change role failed");
      await loadUsers();
    }
  });
  roleCell.appendChild(select);

  const actions = document.createElement("td");
  const del = document.createElement("button");
  del.type = "button";
  del.className = "btn btn-sm btn-outline-danger user-delete-btn";
  del.textContent = "Delete";
  del.setAttribute("aria-label", `Delete ${user.email}`);
  del.addEventListener("click", async () => {
    if (!confirm(`Remove ${user.email}?`)) return;
    try {
      await fetchJson(api(user.email), { method: "DELETE" });
      if (user.email === document.getElementById("users-card-body").dataset.currentUser) {
        // You removed yourself: you no longer have access.
        window.location.href = "/";
        return;
      }
      showToast("Removed", user.email);
      await loadUsers();
    } catch (e) {
      handleFetchError(e, "Delete failed");
    }
  });
  actions.appendChild(del);

  tr.append(email, roleCell, actions);
  return tr;
}

// Only the newest load updates the table, so overlapping loads can't
// append the list twice.
let loadSeq = 0;

async function loadUsers() {
  const seq = ++loadSeq;
  const tbody = document.querySelector("#users-table tbody");
  try {
    const data = await fetchJson("/api/users");
    if (seq !== loadSeq) return;
    tbody.querySelectorAll("tr").forEach((tr) => {
      if (tr.dataset.email !== data.admin) tr.remove();
    });
    for (const user of data.users) tbody.appendChild(userRow(user));
  } catch (e) {
    handleFetchError(e, "Loading users failed");
  }
}

document.addEventListener("DOMContentLoaded", () => {
  const form = document.getElementById("add-user-form");
  if (!form) return;
  form.addEventListener("submit", async (e) => {
    e.preventDefault();
    const email = document.getElementById("user-email").value.trim();
    const role = document.getElementById("user-role").value;
    try {
      await fetchJson(api(email), {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ role }),
      });
      showToast("Added", `${email} (${role})`);
      form.reset();
      await loadUsers();
    } catch (err) {
      handleFetchError(err, "Add user failed");
    }
  });
  loadUsers();
});
