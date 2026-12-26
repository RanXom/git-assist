(function () {
  "use strict";

  const flash = document.getElementById("flash");
  const refreshBtn = document.getElementById("refresh-btn");

  let dirty = false;

  function showFlash(msg, kind) {
    if (!flash) return;
    flash.textContent = msg;
    flash.className = "flash " + (kind || "error");
    flash.scrollIntoView({ behavior: "smooth", block: "nearest" });
  }

  async function postJSON(url, body) {
    const res = await fetch(url, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(body),
    });
    let data = null;
    try {
      data = await res.json();
    } catch (e) {
      /* non-JSON response */
    }
    if (!res.ok) {
      const msg = data && (data.message || data.error) ? data.message || data.error : "HTTP " + res.status;
      throw new Error(msg);
    }
    return data;
  }

  const cards = Array.prototype.slice.call(document.querySelectorAll(".run-card"));

  cards.forEach(function (card) {
    const id = card.dataset.runId;
    const ta = card.querySelector(".commit-message");
    const noteInput = card.querySelector(".note-input");
    const approveBtn = card.querySelector(".btn-approve");
    const rejectBtn = card.querySelector(".btn-reject");
    const resultBox = card.querySelector(".run-result");
    const editHint = card.querySelector(".edit-hint");

    if (ta) ta.dataset.baseline = ta.value;

    function isEdited() {
      if (!ta) return false;
      return ta.value.trim() !== (ta.dataset.baseline || "").trim();
    }

    card.addEventListener("input", function (ev) {
      if (ev.target === ta || ev.target === noteInput) dirty = true;
      if (ev.target === ta && editHint) {
        const edited = isEdited();
        editHint.classList.toggle("hidden", !edited);
        if (approveBtn && !approveBtn.disabled) {
          approveBtn.textContent = edited ? "Approve edited message & commit" : "Approve & commit";
        }
      }
    });

    if (approveBtn) {
      approveBtn.addEventListener("click", async function () {
        if (ta && !ta.value.trim()) {
          showFlash("Commit message must not be empty.", "error");
          ta.focus();
          return;
        }
        const payload = {
          actor: "web",
          note: noteInput ? noteInput.value : "",
          push: !!(card.querySelector(".push-toggle") && card.querySelector(".push-toggle").checked),
          open_draft_pr: !!(card.querySelector(".pr-toggle") && card.querySelector(".pr-toggle").checked),
          force_override: !!(card.querySelector(".force-override") && card.querySelector(".force-override").checked),
        };
        if (isEdited()) payload.edited_commit_message = ta.value;

        approveBtn.disabled = true;
        rejectBtn.disabled = true;
        approveBtn.textContent = "Working…";
        if (resultBox) {
          resultBox.hidden = false;
          resultBox.className = "run-result";
          resultBox.textContent = "Recording approval and executing…";
        }
        try {
          const run = await postJSON("/runs/" + encodeURIComponent(id) + "/approve", payload);
          let text = "Committed " + String(run.commit_sha || "").slice(0, 7) + " on " + run.branch;
          if (run.pr_url) text += " · draft PR: " + run.pr_url;
          if (run.error_message) text += " · " + run.error_message;
          if (run.already_done) text = "Already committed " + String(run.commit_sha || "").slice(0, 7) + " on " + run.branch;
          if (resultBox) {
            resultBox.className = "run-result ok";
            resultBox.textContent = text + " — reloading…";
          }
          dirty = false;
          window.setTimeout(function () { window.location.reload(); }, 600);
        } catch (err) {
          if (resultBox) {
            resultBox.className = "run-result error";
            resultBox.textContent = err.message;
          }
          showFlash(err.message, "error");
          approveBtn.disabled = false;
          rejectBtn.disabled = false;
          approveBtn.textContent = isEdited() ? "Approve edited message & commit" : "Approve & commit";
        }
      });
    }

    if (rejectBtn) {
      rejectBtn.addEventListener("click", async function () {
        rejectBtn.disabled = true;
        if (approveBtn) approveBtn.disabled = true;
        try {
          await postJSON("/runs/" + encodeURIComponent(id) + "/reject", {
            actor: "web",
            reason: noteInput ? noteInput.value : "",
          });
          dirty = false;
          window.location.reload();
        } catch (err) {
          showFlash(err.message, "error");
          rejectBtn.disabled = false;
          if (approveBtn) approveBtn.disabled = false;
        }
      });
    }
  });

  // --- Autopilot strip -----------------------------------------------------
  const autoTickBtn = document.getElementById("auto-tick-btn");
  const autoToggleBtn = document.getElementById("auto-toggle-btn");

  async function postAutopilot(path) {
    const res = await fetch(path, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: "{}",
    });
    let data = null;
    try {
      data = await res.json();
    } catch (e) {
      /* non-JSON */
    }
    if (!res.ok) {
      const msg = data && (data.message || data.error) ? data.message || data.error : "HTTP " + res.status;
      throw new Error(msg);
    }
    return data;
  }

  if (autoTickBtn) {
    autoTickBtn.addEventListener("click", async function () {
      const label = autoTickBtn.textContent;
      autoTickBtn.disabled = true;
      if (autoToggleBtn) autoToggleBtn.disabled = true;
      autoTickBtn.textContent = "Running cycle…";
      dirty = false;
      try {
        const data = await postAutopilot("/autopilot/tick");
        const r = data && data.result ? data.result : {};
        const line = (r.verdict || "CYCLE") + (r.reason ? " — " + r.reason : "");
        if (flash) {
          flash.textContent = "Autopilot cycle: " + line + " — reloading…";
          flash.className = "flash ok";
        }
        window.setTimeout(function () { window.location.reload(); }, 800);
      } catch (err) {
        showFlash(err.message, "error");
        autoTickBtn.disabled = false;
        autoTickBtn.textContent = label;
        if (autoToggleBtn) autoToggleBtn.disabled = false;
      }
    });
  }

  if (autoToggleBtn) {
    autoToggleBtn.addEventListener("click", async function () {
      const paused = autoToggleBtn.dataset.paused === "true";
      autoToggleBtn.disabled = true;
      if (autoTickBtn) autoTickBtn.disabled = true;
      try {
        await postAutopilot(paused ? "/autopilot/resume" : "/autopilot/pause");
        dirty = false;
        window.location.reload();
      } catch (err) {
        showFlash(err.message, "error");
        autoToggleBtn.disabled = false;
        if (autoTickBtn) autoTickBtn.disabled = false;
      }
    });
  }

  if (refreshBtn) {
    refreshBtn.addEventListener("click", function () {
      dirty = false;
      window.location.reload();
    });
  }

  // Poll the queue every 5s and reload when the set of pending runs changes.
  // Never reload while the user has unsaved edits in a form.
  function pendingSignatureFromDOM() {
    return cards
      .map(function (c) { return c.dataset.runId; })
      .sort()
      .join(",");
  }
  const initialSignature = pendingSignatureFromDOM();

  window.setInterval(async function () {
    if (dirty) return;
    try {
      const res = await fetch("/runs?status=PENDING_APPROVAL", { headers: { Accept: "application/json" } });
      if (!res.ok) return;
      const data = await res.json();
      const ids = (data.runs || []).map(function (r) { return r.id; }).sort().join(",");
      if (ids !== initialSignature) window.location.reload();
    } catch (e) {
      /* offline or server restarting: ignore */
    }
  }, 5000);
})();
