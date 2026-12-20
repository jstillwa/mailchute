/* Progressive enhancement for the Pachinko sorting board.
 * Uses DOM element creation and textContent only; self-hosted assets only.
 */
(function () {
  "use strict";

  document.documentElement.classList.add("has-js");

  function prefersReducedMotion() {
    return Boolean(window.matchMedia && window.matchMedia("(prefers-reduced-motion: reduce)").matches);
  }
  var animTimer = null;
  var toastTimer = null;
  var pendingBoardSwap = null;
  var activePathBin = "";
  var lastDialogOpener = null;
  var boundCloseDialogs = typeof WeakSet === "function" ? new WeakSet() : null;
  var assistantInFlightCtxs = typeof WeakSet === "function" ? new WeakSet() : null;
  var assistantInFlightCount = 0;
  var inFlightDisabledByCtx = typeof WeakMap === "function" ? new WeakMap() : null;

  function instantScrollY(targetY) {
    var y = Math.max(0, targetY);
    try {
      window.scrollTo({ top: y, left: window.scrollX, behavior: "instant" });
    } catch (err) {
      window.scrollTo(window.scrollX, y);
    }
  }

  function clearAnim() {
    if (animTimer !== null) {
      window.clearTimeout(animTimer);
      animTimer = null;
    }
  }

  function clearTraceHighlights() {
    document.querySelectorAll(".peg-token").forEach(function (tok) {
      tok.remove();
    });
    document.querySelectorAll(".peg.is-lit, .peg.is-active").forEach(function (el) {
      el.classList.remove("is-lit", "is-active");
    });
    document.querySelectorAll(".lane.is-lit, .lane.is-active-lane").forEach(function (el) {
      el.classList.remove("is-lit", "is-active-lane");
    });
    document.querySelectorAll(".lanes.has-lit, .lanes.has-active").forEach(function (el) {
      el.classList.remove("has-lit", "has-active");
    });
    document.querySelectorAll(".stop-cap.is-lit, .stop-cap.is-active").forEach(function (el) {
      el.classList.remove("is-lit", "is-active");
    });
    document.querySelectorAll(".bin.is-landing, .bin.is-bump").forEach(function (el) {
      el.classList.remove("is-landing", "is-bump");
    });
    document.querySelectorAll(".trace-step.is-current").forEach(function (el) {
      el.classList.remove("is-current");
    });
  }

  function findPeg(nodeId) {
    if (!nodeId) {
      return null;
    }
    return document.querySelector('.peg[data-node-id="' + CSS.escape(nodeId) + '"]');
  }

  function findLane(parentId, branchId) {
    if (!parentId || !branchId) {
      return null;
    }
    return document.querySelector(
      '.lane[data-parent-id="' + CSS.escape(parentId) + '"][data-branch-id="' + CSS.escape(branchId) + '"]'
    );
  }

  function applyTraceUpTo(count, finalize, skipBump) {
    clearTraceHighlights();
    var steps = Array.prototype.slice.call(document.querySelectorAll(".trace-step[data-step-node]"));
    if (steps.length === 0) {
      return;
    }
    var limit = Math.min(count, steps.length);
    var seenPeg = {};
    for (var i = 0; i < limit; i++) {
      var stepEl = steps[i];
      var nodeId = stepEl.dataset.stepNode || "";
      var lanesRaw = stepEl.dataset.stepLanes || "";
      var laneIds = lanesRaw ? lanesRaw.split("\x1f").filter(Boolean) : [];
      var isCurrent = i === limit - 1;
      if (isCurrent) {
        stepEl.classList.add("is-current");
      }
      var peg = findPeg(nodeId);
      if (peg) {
        peg.classList.add("is-lit");
        if (isCurrent && !finalize) {
          peg.classList.add("is-active");
        }
        if (!seenPeg[nodeId]) {
          seenPeg[nodeId] = true;
          var tok = document.createElement("span");
          tok.className = "peg-token";
          tok.textContent = String(i + 1);
          peg.appendChild(tok);
        }
      }
      for (var li = 0; li < laneIds.length; li++) {
        var lane = findLane(nodeId, laneIds[li]);
        if (lane) {
          lane.classList.add("is-lit");
          if (isCurrent) {
            lane.classList.add("is-active-lane");
          }
          var lanesWrap = lane.parentElement;
          if (lanesWrap && lanesWrap.classList.contains("lanes")) {
            lanesWrap.classList.add("has-lit");
            if (isCurrent) {
              lanesWrap.classList.add("has-active");
            }
          }
        }
      }
    }

    if (finalize || limit >= steps.length) {
      var resEl = document.getElementById("trace-result");
      var bin = resEl ? resEl.dataset.stepBin || "" : "";
      if (bin) {
        document.querySelectorAll(".bin[data-bin]").forEach(function (binEl) {
          if (binEl.dataset.bin === bin) {
            binEl.classList.add("is-landing");
            if (!skipBump) {
              binEl.classList.add("is-bump");
            }
          }
        });
        document.querySelectorAll(".stop-cap[data-bin]").forEach(function (capEl) {
          if (capEl.dataset.bin === bin && capEl.closest(".t-node")) {
            var parentPeg = capEl.closest(".t-node").querySelector(".peg.is-lit");
            if (parentPeg) {
              capEl.classList.add("is-lit", "is-active");
            }
          }
        });
      }
    }
  }

  function animateTrace() {
    clearAnim();
    var steps = document.querySelectorAll(".trace-step[data-step-node]");
    if (steps.length === 0) {
      return;
    }
    if (prefersReducedMotion()) {
      applyTraceUpTo(steps.length, true);
      return;
    }
    var idx = 1;
    function tick() {
      var done = idx >= steps.length;
      applyTraceUpTo(idx, done);
      if (!done) {
        idx += 1;
        animTimer = window.setTimeout(tick, 320);
      }
    }
    tick();
  }

  function applyBinPathHighlights() {
    var board = document.getElementById("board");
    if (!board) {
      return;
    }

    document.querySelectorAll(".peg.is-path, .lane.is-path, .stop-cap.is-path, .bin.is-picked").forEach(function (el) {
      el.classList.remove("is-path", "is-picked");
    });
    document.querySelectorAll(".lanes.has-path").forEach(function (el) {
      el.classList.remove("has-path");
    });

    if (!activePathBin) {
      board.classList.remove("is-tracing-bin");
      return;
    }

    board.classList.add("is-tracing-bin");
    document.querySelectorAll("[data-bin-paths]").forEach(function (el) {
      var list = (el.dataset.binPaths || "").split("\x1f");
      if (list.indexOf(activePathBin) !== -1) {
        el.classList.add("is-path");
        var parentLanes = el.parentElement;
        if (parentLanes && parentLanes.classList.contains("lanes")) {
          parentLanes.classList.add("has-path");
        }
      }
    });
    document.querySelectorAll(".stop-cap[data-bin]").forEach(function (cap) {
      if (cap.dataset.bin === activePathBin) {
        cap.classList.add("is-path");
      }
    });
    document.querySelectorAll(".bin[data-bin]").forEach(function (binEl) {
      if (binEl.dataset.bin === activePathBin) {
        binEl.classList.add("is-picked");
      }
    });
  }

  function toggleBinPath(binName) {
    if (activePathBin === binName) {
      activePathBin = "";
    } else {
      activePathBin = binName;
    }
    applyBinPathHighlights();
  }

  function resyncActivePathBin() {
    if (!activePathBin) {
      return;
    }
    var stillExists = false;
    document.querySelectorAll(".bin-button[data-bin], .stop-pill[data-bin]").forEach(function (btn) {
      if (btn.dataset.bin === activePathBin) {
        stillExists = true;
      }
    });
    if (!stillExists) {
      activePathBin = "";
    }
    applyBinPathHighlights();
  }

  function clearToastTimer() {
    if (toastTimer !== null) {
      window.clearTimeout(toastTimer);
      toastTimer = null;
    }
  }

  function bindToast() {
    var toast = document.getElementById("toast");
    if (!toast || toast.hidden) {
      clearToastTimer();
      return;
    }
    clearToastTimer();
    if (toast.dataset.autoDismiss === "true") {
      toastTimer = window.setTimeout(function () {
        toastTimer = null;
        var currentToast = document.getElementById("toast");
        if (currentToast) {
          currentToast.hidden = true;
        }
      }, 5000);
    }
  }

  function showToastMessage(msg, autoDismiss) {
    clearToastTimer();
    var toast = document.getElementById("toast");
    if (!toast) {
      return;
    }
    var span = toast.querySelector("span");
    if (!span) {
      span = document.createElement("span");
      toast.insertBefore(span, toast.firstChild);
    }
    span.textContent = msg;
    if (autoDismiss) {
      toast.setAttribute("data-auto-dismiss", "true");
    } else {
      toast.removeAttribute("data-auto-dismiss");
    }
    toast.hidden = false;
    bindToast();
  }

  function isDialogModal(dialog) {
    if (!dialog || typeof dialog.matches !== "function") {
      return false;
    }
    try {
      return dialog.matches(":modal");
    } catch (err) {
      return false;
    }
  }

  function upgradeOpenDialogs() {
    document.querySelectorAll('dialog[data-open="true"]').forEach(function (dialog) {
      if (typeof dialog.showModal === "function" && !isDialogModal(dialog)) {
        // Server-rendered dialogs start with open as non-modal; clear it before showModal.
        if (dialog.hasAttribute("open")) {
          dialog.removeAttribute("open");
        }
        if (dialog.open) {
          dialog.close();
        }
        dialog.showModal();
      }
    });
  }

  function bindInspectorDialog() {
    upgradeOpenDialogs();
    var dialog = document.getElementById("inspector");
    if (!dialog || typeof dialog.showModal !== "function") {
      return;
    }
    var alreadyBound = boundCloseDialogs ? boundCloseDialogs.has(dialog) : Boolean(dialog._mcCloseBound);
    if (!alreadyBound) {
      if (boundCloseDialogs) {
        boundCloseDialogs.add(dialog);
      } else {
        dialog._mcCloseBound = true;
      }
      dialog.addEventListener("close", function () {
        if (lastDialogOpener && lastDialogOpener.isConnected && typeof lastDialogOpener.focus === "function") {
          lastDialogOpener.focus({ preventScroll: true });
        } else {
          var traceHeading = document.getElementById("trace-heading");
          if (traceHeading && typeof traceHeading.focus === "function") {
            traceHeading.focus({ preventScroll: true });
          }
        }
      });
    }
  }

  function bindBoardDelegation() {
    document.addEventListener("change", function (ev) {
      var target = ev.target;
      if (!target || !target.closest) {
        return;
      }
      var ruleSel = target.closest(".js-rule-field-select");
      if (ruleSel) {
        syncRuleEditorForm(ruleSel);
        return;
      }
      var actionSel = target.closest(".js-action-placement-select");
      if (actionSel) {
        syncActionEditorForm(actionSel);
        return;
      }
      var sel = target.closest("#template-select");
      if (!sel || !sel.value) {
        return;
      }
      var activeForm = document.getElementById("template-form");
      if (!activeForm) {
        return;
      }
      if (typeof activeForm.requestSubmit === "function") {
        activeForm.requestSubmit();
      } else {
        activeForm.submit();
      }
    });

    document.addEventListener("click", function (ev) {
      if (!ev.target) {
        return;
      }

      if (ev.target.tagName === "DIALOG" && ev.target.hasAttribute("data-open")) {
        var rect = ev.target.getBoundingClientRect();
        var outside =
          ev.clientX < rect.left ||
          ev.clientX > rect.right ||
          ev.clientY < rect.top ||
          ev.clientY > rect.bottom;
        if (outside && typeof ev.target.close === "function") {
          ev.target.close();
          return;
        }
      }

      if (typeof ev.target.closest !== "function") {
        return;
      }

      var dismissBtn = ev.target.closest("[data-dismiss-toast]");
      if (dismissBtn) {
        clearToastTimer();
        var currentToast = document.getElementById("toast");
        if (currentToast) {
          currentToast.hidden = true;
        }
        return;
      }

      var inspectorCloseBtn = ev.target.closest("#inspector-close");
      if (inspectorCloseBtn) {
        var inspectorDlg = document.getElementById("inspector");
        if (inspectorDlg && typeof inspectorDlg.close === "function") {
          inspectorDlg.close();
        }
        return;
      }

      var binBtn = ev.target.closest(".bin-button[data-bin], .stop-pill[data-bin]");
      if (binBtn) {
        toggleBinPath(binBtn.dataset.bin || "");
        return;
      }

      var openBtn = ev.target.closest("[data-open-inspector]");
      if (openBtn) {
        var dialog = document.getElementById("inspector");
        var wantedId = openBtn.dataset.inspectId || "";
        var currentId = dialog ? dialog.dataset.inspectId || "" : "";
        if (dialog && typeof dialog.showModal === "function" && dialog.dataset.populated === "true" && wantedId !== "" && wantedId === currentId) {
          ev.preventDefault();
          lastDialogOpener = openBtn;
          if (!isDialogModal(dialog)) {
            if (dialog.hasAttribute("open")) {
              dialog.removeAttribute("open");
            }
            if (dialog.open) {
              dialog.close();
            }
            dialog.showModal();
          }
        }
        return;
      }

      var animBtn = ev.target.closest("#trace-animate");
      if (animBtn) {
        animateTrace();
        return;
      }

      var removeSenderBtn = ev.target.closest("[data-remove-sender]");
      if (removeSenderBtn) {
        var emailToRemove = (removeSenderBtn.dataset.removeSender || "").trim().toLowerCase();
        var inputId = removeSenderBtn.dataset.targetInput || "";
        var listId = removeSenderBtn.dataset.chipsList || "";
        removeSenderFromEditor(inputId, listId, emailToRemove);
        return;
      }

      var addSenderBtn = ev.target.closest("[data-add-sender-from]");
      if (addSenderBtn) {
        var queryEl = document.getElementById(addSenderBtn.dataset.addSenderFrom || "");
        var targetInputId = addSenderBtn.dataset.targetInput || "";
        var targetListId = addSenderBtn.dataset.chipsList || "";
        if (queryEl) {
          var rawEmail = queryEl.value.trim().toLowerCase();
          if (rawEmail) {
            addSenderToEditor(targetInputId, targetListId, rawEmail, "");
            queryEl.value = "";
            var nodeKey = targetInputId.replace(/^val-/, "");
            var resultsBox = document.getElementById("gal-results-" + nodeKey);
            if (resultsBox) {
              while (resultsBox.firstChild) {
                resultsBox.removeChild(resultsBox.firstChild);
              }
            }
          }
        }
        return;
      }

      var galOption = ev.target.closest(".gal-option[data-gal-email]");
      if (galOption) {
        var nodeId = galOption.dataset.galNode || "";
        var pickedEmail = (galOption.dataset.galEmail || "").trim().toLowerCase();
        var pickedName = galOption.dataset.galName || "";
        if (nodeId && pickedEmail) {
          addSenderToEditor("val-" + nodeId, "sender-chips-" + nodeId, pickedEmail, pickedName);
          var qEl = document.getElementById("gal-q-" + nodeId);
          if (qEl) {
            qEl.value = "";
          }
          var box = document.getElementById("gal-results-" + nodeId);
          if (box) {
            while (box.firstChild) {
              box.removeChild(box.firstChild);
            }
          }
        }
      }
    });
  }

  function splitEmailTerms(raw) {
    return String(raw || "")
      .split(",")
      .map(function (part) {
        return part.trim().toLowerCase();
      })
      .filter(Boolean);
  }

  function createSenderChip(inputId, listId, email, displayName) {
    var li = document.createElement("li");
    li.className = "sender-chip";
    li.setAttribute("data-email", email);

    if (displayName) {
      var strong = document.createElement("strong");
      strong.textContent = displayName;
      li.appendChild(strong);
      li.appendChild(document.createTextNode(" "));
      var spanEmail = document.createElement("span");
      spanEmail.className = "mono";
      spanEmail.textContent = "<" + email + ">";
      li.appendChild(spanEmail);
    } else {
      var plainSpan = document.createElement("span");
      plainSpan.className = "mono";
      plainSpan.textContent = email;
      li.appendChild(plainSpan);
    }

    var rmBtn = document.createElement("button");
    rmBtn.type = "button";
    rmBtn.className = "sender-chip-remove js-only";
    rmBtn.setAttribute("data-remove-sender", email);
    rmBtn.setAttribute("data-target-input", inputId);
    rmBtn.setAttribute("data-chips-list", listId);
    rmBtn.setAttribute("aria-label", "Remove " + email);
    rmBtn.textContent = "×";
    li.appendChild(rmBtn);
    return li;
  }

  function lookupGALDisplayName(nodeId, email) {
    var list = document.getElementById("gal-people-" + nodeId);
    if (!list) {
      return "";
    }
    var target = String(email || "").toLowerCase();
    for (var i = 0; i < list.options.length; i++) {
      var opt = list.options[i];
      if ((opt.value || "").trim().toLowerCase() === target) {
        return (opt.textContent || "").replace(/\s*\([^)]*\)\s*$/, "").trim();
      }
    }
    return "";
  }

  function syncRuleEditorForm(selectEl) {
    var form = selectEl.closest("form");
    if (!form || !selectEl.options || selectEl.selectedIndex < 0) {
      return;
    }
    var opt = selectEl.options[selectEl.selectedIndex];
    var prevMode = selectEl.dataset.prevRuleMode || "";
    var mode = opt.dataset.ruleMode || "text";
    var inputLabel = opt.dataset.inputLabel || "";
    var placeholder = opt.dataset.placeholder || "";
    var hint = opt.dataset.hint || "";
    var nodeId = selectEl.dataset.nodeId || "";

    var fromPanel = form.querySelector('[data-rule-panel="from"]');
    var valuePanel = form.querySelector('[data-rule-panel="value"]');
    var groupPanel = form.querySelector('[data-rule-panel="from_group"]');
    var flagPanel = form.querySelector('[data-rule-panel="flag"]');

    var showFrom = mode === "from";
    var showValue = mode !== "from_group" && mode !== "flag";
    var showGroup = mode === "from_group";
    var showFlag = mode === "flag";

    if (fromPanel) {
      fromPanel.hidden = !showFrom;
    }
    if (valuePanel) {
      valuePanel.hidden = !showValue;
      var valCtrl = valuePanel.querySelector('[name="value"]');
      if (valCtrl) {
        valCtrl.disabled = !showValue;
        valCtrl.placeholder = placeholder;
        if (mode === "age_days") {
          if (valCtrl.value.trim() !== "" && !/^\d+$/.test(valCtrl.value.trim())) {
            valCtrl.value = "";
          }
          valCtrl.type = "number";
          valCtrl.setAttribute("min", "0");
          valCtrl.setAttribute("max", "3650");
          valCtrl.setAttribute("step", "1");
        } else {
          if (prevMode === "from" && mode !== "from" && valCtrl.value.trim().toLowerCase() === "boss@example.com") {
            valCtrl.value = "";
          }
          valCtrl.type = "text";
          valCtrl.removeAttribute("min");
          valCtrl.removeAttribute("max");
          valCtrl.removeAttribute("step");
        }
        if (showFrom && nodeId) {
          var chipsList = document.getElementById("sender-chips-" + nodeId);
          if (chipsList) {
            while (chipsList.firstChild) {
              chipsList.removeChild(chipsList.firstChild);
            }
            var terms = splitEmailTerms(valCtrl.value);
            for (var ti = 0; ti < terms.length; ti++) {
              var term = terms[ti];
              chipsList.appendChild(createSenderChip("val-" + nodeId, "sender-chips-" + nodeId, term, lookupGALDisplayName(nodeId, term)));
            }
          }
        }
      }
      var valLabelEl = valuePanel.querySelector("[data-rule-value-label]");
      if (valLabelEl) {
        valLabelEl.textContent = inputLabel;
      }
      var valHintEl = valuePanel.querySelector("[data-rule-value-hint]");
      if (valHintEl) {
        valHintEl.textContent = hint;
      }
    }
    if (groupPanel) {
      groupPanel.hidden = !showGroup;
      var grpCtrl = groupPanel.querySelector('[name="value"]');
      if (grpCtrl) {
        grpCtrl.disabled = !showGroup;
      }
    }
    if (flagPanel) {
      flagPanel.hidden = !showFlag;
      var flagHintEl = flagPanel.querySelector("[data-rule-flag-hint]");
      if (flagHintEl) {
        flagHintEl.textContent = showFlag ? hint : "";
      }
    }

    selectEl.dataset.prevRuleMode = mode;
  }

  function syncActionEditorForm(selectEl) {
    var form = selectEl.closest("form");
    if (!form) {
      return;
    }
    var placement = selectEl.value;
    var folderPanel = form.querySelector('[data-action-panel="folder"]');
    if (folderPanel) {
      var showFolder = placement === "move_folder";
      folderPanel.hidden = !showFolder;
      var folderInput = folderPanel.querySelector('input[name="folder"]');
      if (folderInput) {
        folderInput.disabled = !showFolder;
      }
    }
    var trackPanel = form.querySelector('[data-action-panel="track_thread"]');
    if (trackPanel) {
      var hideTrack = placement === "none";
      trackPanel.hidden = hideTrack;
      var trackInput = trackPanel.querySelector('input[name="track_thread"]');
      if (trackInput) {
        trackInput.disabled = hideTrack;
      }
    }
    var hintEl = form.querySelector("[data-action-continue-hint]");
    if (hintEl) {
      hintEl.textContent = placement === "none"
        ? "Modify-only actions automatically continue to the next step."
        : "This placement ends the path here (STOP).";
    }
  }

  function addSenderToEditor(inputId, listId, email, displayName) {
    var inputEl = document.getElementById(inputId);
    var listEl = document.getElementById(listId);
    if (!inputEl || !listEl || !email) {
      return;
    }
    var current = splitEmailTerms(inputEl.value);
    if (current.indexOf(email) !== -1) {
      return;
    }
    current.push(email);
    inputEl.value = current.join(", ");
    listEl.appendChild(createSenderChip(inputId, listId, email, displayName));
  }

  function removeSenderFromEditor(inputId, listId, email) {
    var inputEl = document.getElementById(inputId);
    var listEl = document.getElementById(listId);
    if (!inputEl || !listEl || !email) {
      return;
    }
    var next = splitEmailTerms(inputEl.value).filter(function (item) {
      return item !== email;
    });
    inputEl.value = next.join(", ");
    Array.prototype.slice.call(listEl.querySelectorAll(".sender-chip")).forEach(function (li) {
      if ((li.dataset.email || "").toLowerCase() === email) {
        li.remove();
      }
    });
  }

  function initTraceOnLoad() {
    clearAnim();
    var trace = document.getElementById("trace");
    if (!trace) {
      clearTraceHighlights();
      return;
    }
    var steps = document.querySelectorAll(".trace-step[data-step-node]");
    if (steps.length === 0) {
      clearTraceHighlights();
      return;
    }
    var autoAnimate = trace.dataset.autoAnimate === "true";
    if (autoAnimate) {
      trace.removeAttribute("data-auto-animate");
    }
    if (autoAnimate && !prefersReducedMotion()) {
      animateTrace();
    } else {
      var shown = parseInt(trace.dataset.shown || String(steps.length), 10);
      if (isNaN(shown) || shown <= 0) {
        shown = steps.length;
      }
      applyTraceUpTo(shown, shown >= steps.length, true);
    }
  }

  function bindEscapeForMenus() {
    document.addEventListener("keydown", function (ev) {
      if (ev.key !== "Escape") {
        return;
      }
      var activeSlot = document.activeElement && document.activeElement.closest ? document.activeElement.closest("details.add-slot[open]") : null;
      var openSlot = activeSlot || document.querySelector("details.add-slot[open]");
      if (openSlot) {
        openSlot.open = false;
        var sum = openSlot.querySelector("summary");
        if (sum && typeof sum.focus === "function") {
          sum.focus({ preventScroll: true });
        }
      }
    });
  }

  function createThinkingDots() {
    var dots = document.createElement("span");
    dots.className = "thinking-dots";
    dots.setAttribute("aria-hidden", "true");
    for (var i = 0; i < 3; i++) {
      var dot = document.createElement("span");
      dot.className = "thinking-dot";
      dots.appendChild(dot);
    }
    return dots;
  }

  function disableSubmitButtons(root, ctx) {
    if (!root || typeof root.querySelectorAll !== "function") {
      return;
    }
    var list = null;
    if (ctx) {
      list = inFlightDisabledByCtx ? inFlightDisabledByCtx.get(ctx) : ctx._mcInFlightButtons;
      if (!list) {
        list = [];
        if (inFlightDisabledByCtx) {
          inFlightDisabledByCtx.set(ctx, list);
        } else {
          ctx._mcInFlightButtons = list;
        }
      }
    }
    root.querySelectorAll('button[type="submit"]').forEach(function (btn) {
      if (btn._mcInFlightDisabled || !btn.disabled) {
        if (!btn._mcInFlightDisabled) {
          btn.disabled = true;
          btn._mcInFlightDisabled = true;
          btn._mcInFlightCount = 0;
        }
        btn._mcInFlightCount += 1;
        if (list) {
          list.push(btn);
        }
      }
    });
  }

  function restoreSubmitButtons(ctx) {
    if (!ctx) {
      return;
    }
    var list = inFlightDisabledByCtx ? inFlightDisabledByCtx.get(ctx) : ctx._mcInFlightButtons;
    if (!list) {
      return;
    }
    if (inFlightDisabledByCtx) {
      inFlightDisabledByCtx.delete(ctx);
    } else {
      delete ctx._mcInFlightButtons;
    }
    for (var i = 0; i < list.length; i++) {
      var btn = list[i];
      if (btn && btn._mcInFlightDisabled) {
        btn._mcInFlightCount = Math.max(0, (btn._mcInFlightCount || 1) - 1);
        if (btn._mcInFlightCount === 0) {
          btn._mcInFlightDisabled = false;
          if (!(ctx._mcBoardSwapped && btn.isConnected && btn.hasAttribute("disabled"))) {
            btn.disabled = false;
          }
        }
      }
    }
  }

  function showAssistantOptimisticThinking(form, ctx) {
    var panel = document.getElementById("assistant-panel");
    if (!panel || !panel.contains(form)) {
      return;
    }
    var body = panel.querySelector(".assistant-body");
    if (!body) {
      return;
    }
    var promptField = form.querySelector('input[name="prompt"]');
    var promptText = promptField ? String(promptField.value || "").trim() : "";
    if (!promptText) {
      return;
    }

    var turnsList = body.querySelector("ol.assistant-turns");
    if (!turnsList) {
      turnsList = document.createElement("ol");
      turnsList.className = "assistant-turns";
      var intro = body.querySelector(":scope > p.hint");
      if (intro) {
        intro.remove();
      }
      var anchor = body.querySelector(".assistant-questions, .assistant-proposal, .assistant-compose");
      if (anchor) {
        body.insertBefore(turnsList, anchor);
      } else {
        body.appendChild(turnsList);
      }
    }

    // Append optimistic user message bubble using createElement + textContent only.
    var userLi = document.createElement("li");
    userLi.className = "assistant-turn assistant-turn--user";
    var userRole = document.createElement("span");
    userRole.className = "assistant-role";
    userRole.textContent = "You";
    var userMsg = document.createElement("p");
    userMsg.className = "assistant-text";
    userMsg.textContent = promptText;
    userLi.appendChild(userRole);
    userLi.appendChild(userMsg);
    turnsList.appendChild(userLi);

    // Append animated thinking bubble with 3 pulsing dots.
    var thinkingLi = document.createElement("li");
    thinkingLi.className = "assistant-turn assistant-turn--assistant assistant-turn--thinking";
    thinkingLi.setAttribute("role", "status");
    thinkingLi.setAttribute("aria-live", "polite");
    var astRole = document.createElement("span");
    astRole.className = "assistant-role";
    astRole.textContent = "Assistant";
    var astMsg = document.createElement("p");
    astMsg.className = "assistant-text";
    astMsg.appendChild(document.createTextNode("Thinking…"));
    astMsg.appendChild(createThinkingDots());
    thinkingLi.appendChild(astRole);
    thinkingLi.appendChild(astMsg);
    turnsList.appendChild(thinkingLi);

    var composeInput = document.getElementById("assistant-prompt");
    if (composeInput) {
      composeInput.value = "";
    }
    disableSubmitButtons(panel, ctx);

    if (typeof thinkingLi.scrollIntoView === "function") {
      var reducedMotion = window.matchMedia && window.matchMedia("(prefers-reduced-motion: reduce)").matches;
      thinkingLi.scrollIntoView({ block: "nearest", behavior: reducedMotion ? "auto" : "smooth" });
    }
  }

  function focusAssistantAfterSwap() {
    var panel = document.getElementById("assistant-panel");
    if (!panel || !panel.open) {
      return;
    }
    var active = document.activeElement;
    if (active && !panel.contains(active)) {
      var tag = (active.tagName || "").toUpperCase();
      if (tag === "INPUT" || tag === "TEXTAREA" || tag === "SELECT") {
        return;
      }
    }
    var applyBtn = panel.querySelector('.assistant-proposal button[type="submit"]');
    if (applyBtn && typeof applyBtn.focus === "function") {
      applyBtn.focus({ preventScroll: true });
      return;
    }
    var composeInput = document.getElementById("assistant-prompt");
    if (composeInput && typeof composeInput.focus === "function") {
      composeInput.focus({ preventScroll: true });
    }
  }

  function setAssistantDrawerOpen(isOpen, focusInput) {
    var workspace = document.getElementById("board-workspace");
    var toggleBtn = document.getElementById("assistant-drawer-toggle");
    var panel = document.getElementById("assistant-panel");
    if (!workspace) {
      return;
    }
    workspace.classList.toggle("is-assistant-open", isOpen);
    if (toggleBtn) {
      toggleBtn.setAttribute("aria-expanded", isOpen ? "true" : "false");
      toggleBtn.textContent = isOpen ? "Hide Assistant" : "Ask Assistant";
    }
    if (panel) {
      panel.open = isOpen;
    }
    if (isOpen && focusInput) {
      var promptInput = document.getElementById("assistant-prompt");
      if (promptInput && typeof promptInput.focus === "function") {
        promptInput.focus({ preventScroll: true });
      }
    }
  }

  function bindAssistantDrawerToggle() {
    document.addEventListener("click", function (ev) {
      var toggleBtn = ev.target.closest("#assistant-drawer-toggle");
      if (!toggleBtn) {
        return;
      }
      var workspace = document.getElementById("board-workspace");
      var currentlyOpen = workspace ? workspace.classList.contains("is-assistant-open") : false;
      setAssistantDrawerOpen(!currentlyOpen, !currentlyOpen);
    });

    document.addEventListener("toggle", function (ev) {
      var panel = ev.target;
      if (!panel || panel.id !== "assistant-panel") {
        return;
      }
      setAssistantDrawerOpen(Boolean(panel.open), false);
    }, true);
  }

  function showChuteOptimisticThinking(form, ctx) {
    var chute = document.getElementById("chute-section");
    if (!chute || !chute.contains(form)) {
      return;
    }
    var deck = chute.querySelector(".deck");
    if (!deck) {
      return;
    }
    Array.prototype.slice.call(chute.querySelectorAll(".chute-thinking-notice")).forEach(function (el) {
      el.remove();
    });

    var msg = form.dataset.thinkingMsg || "Working…";
    var notice = document.createElement("div");
    notice.className = "chute-thinking-notice";
    notice.setAttribute("role", "status");
    notice.setAttribute("aria-live", "polite");
    notice.appendChild(document.createTextNode(msg));
    notice.appendChild(createThinkingDots());

    var actions = deck.querySelector(".deck-actions");
    if (actions && actions.nextSibling) {
      deck.insertBefore(notice, actions.nextSibling);
    } else {
      deck.appendChild(notice);
    }

    disableSubmitButtons(chute, ctx);
  }

  function showCoachOptimisticThinking(form, ctx) {
    Array.prototype.slice.call(form.querySelectorAll(".coach-thinking-notice")).forEach(function (el) {
      el.remove();
    });

    var msg = form.dataset.thinkingMsg || "Reviewing this AI step for clearer wording…";
    var notice = document.createElement("span");
    notice.className = "coach-thinking-notice";
    notice.setAttribute("role", "status");
    notice.setAttribute("aria-live", "polite");
    notice.appendChild(document.createTextNode(msg));
    notice.appendChild(createThinkingDots());
    form.appendChild(notice);

    disableSubmitButtons(form, ctx);
  }

  function bindAssistantAsyncUI() {
    document.addEventListener("htmx:before:request", function (ev) {
      var ctx = ev.detail && ev.detail.ctx;
      var source = (ctx && ctx.sourceElement) || ev.target;
      var target = ctx && ctx.target;
      var method = ctx && ctx.request && ctx.request.method ? String(ctx.request.method).toUpperCase() : "";

      var astForm = source && source.closest ? source.closest(".assistant-async-form") : null;
      if (astForm) {
        var panel = document.getElementById("assistant-panel");
        if (panel) {
          panel.setAttribute("hx-morph-skip", "");
        }
        if (ctx) {
          assistantInFlightCount += 1;
          if (assistantInFlightCtxs) {
            assistantInFlightCtxs.add(ctx);
          } else {
            ctx._mcAssistantInFlight = true;
          }
        }
        showAssistantOptimisticThinking(astForm, ctx);
        return;
      }

      var form = source && source.closest ? source.closest("form") : null;
      if (!form && target && target.closest) {
        form = target.closest("form");
      }
      if (form && method === "GET" && target && target.id && target.id.indexOf("jira-editor-") === 0) {
        disableSubmitButtons(form, ctx);
        return;
      }
      if (
        form &&
        method === "POST" &&
        ((target && target.id === "board-fragment") || form.getAttribute("hx-target") === "#board-fragment")
      ) {
        form.querySelectorAll('[hx-get^="/integrations/jira-editor"]').forEach(function (ctrl) {
          ctrl.dispatchEvent(new Event("htmx:abort"));
        });
        disableSubmitButtons(form, ctx);
      }

      var chuteForm = source && source.closest ? source.closest(".chute-async-form") : null;
      if (chuteForm) {
        showChuteOptimisticThinking(chuteForm, ctx);
        return;
      }
      var coachForm = source && source.closest ? source.closest(".coach-async-form") : null;
      if (coachForm) {
        showCoachOptimisticThinking(coachForm, ctx);
      }
    });

    function cleanupAsyncThinking(ev) {
      var ctx = ev.detail && ev.detail.ctx;
      var source = (ctx && ctx.sourceElement) || ev.target;
      var target = ctx && ctx.target;
      var panel = document.getElementById("assistant-panel");
      if (panel && (!source || panel.contains(source))) {
        Array.prototype.slice.call(panel.querySelectorAll(".assistant-turn--thinking")).forEach(function (el) {
          el.remove();
        });
        var isAssistantReq = target
          ? target.id === "assistant-panel"
          : Boolean(source && panel.contains(source) && !(source.closest && source.closest('form[hx-target="#board-fragment"]')));
        if ((ev.type === "htmx:response:error" || ev.type === "htmx:error") && isAssistantReq) {
          focusAssistantAfterSwap();
        }
      }
      var chute = document.getElementById("chute-section");
      if (chute && (!source || chute.contains(source))) {
        Array.prototype.slice.call(chute.querySelectorAll(".chute-thinking-notice")).forEach(function (el) {
          el.remove();
        });
      }
      var coachForm = source && source.closest ? source.closest(".coach-async-form") : null;
      if (coachForm) {
        Array.prototype.slice.call(coachForm.querySelectorAll(".coach-thinking-notice")).forEach(function (el) {
          el.remove();
        });
      }
    }

    document.addEventListener("htmx:response:error", cleanupAsyncThinking);
    document.addEventListener("htmx:error", cleanupAsyncThinking);
    document.addEventListener("htmx:finally:request", function (ev) {
      var ctx = ev.detail && ev.detail.ctx;
      if (ctx && (assistantInFlightCtxs ? assistantInFlightCtxs.has(ctx) : ctx._mcAssistantInFlight)) {
        if (assistantInFlightCtxs) {
          assistantInFlightCtxs.delete(ctx);
        } else {
          ctx._mcAssistantInFlight = false;
        }
        assistantInFlightCount = Math.max(0, assistantInFlightCount - 1);
        if (assistantInFlightCount === 0) {
          var curPanel = document.getElementById("assistant-panel");
          if (curPanel) {
            curPanel.removeAttribute("hx-morph-skip");
          }
        }
      }
      restoreSubmitButtons(ctx);
      if (!ctx || ctx.status !== "swapped" || ctx._mcSwapBlocked) {
        cleanupAsyncThinking(ev);
      }
    });
  }

  var boardFitEnabled = true;
  var boardResizeObserver = null;
  var observedBoardEl = null;
  var observedTreeEl = null;

  function syncBoardFit() {
    var board = document.getElementById("board");
    var stage = document.getElementById("board-fit-stage");
    var tree = stage ? stage.querySelector(".tree") : null;
    var toggleBtn = document.getElementById("board-zoom-toggle");
    if (!board || !stage || !tree) {
      return;
    }

    var prevScrollY = window.scrollY;
    var prevBoardLeft = board.scrollLeft;
    var desktop = window.matchMedia && window.matchMedia("(min-width: 47.5rem)").matches;

    if (!desktop) {
      tree.style.transform = "";
      stage.style.width = "";
      stage.style.height = "";
      stage.style.maxWidth = "";
      board.style.overflowX = "";
      board.classList.remove("is-fit-mode");
      if (toggleBtn) {
        toggleBtn.setAttribute("aria-pressed", boardFitEnabled ? "true" : "false");
        toggleBtn.textContent = boardFitEnabled ? "Fit to width" : "Zoom: 100%";
      }
      return;
    }

    board.classList.toggle("is-fit-mode", boardFitEnabled);

    // Clear transform and width only; stage height and board overflowX stay locked until new values apply.
    tree.style.transform = "";
    stage.style.width = "";
    stage.style.maxWidth = "";

    var avail = Math.max(200, board.clientWidth - 16);
    var naturalW = tree.scrollWidth;
    var naturalH = tree.scrollHeight;
    var scale = 1;

    if (boardFitEnabled && naturalW > avail + 1) {
      scale = Math.max(0.45, avail / naturalW);
      var scaledW = Math.ceil(naturalW * scale);
      tree.style.transform = "scale(" + scale.toFixed(4) + ")";
      stage.style.width = scaledW + "px";
      stage.style.height = scale < 0.9999 ? Math.ceil(naturalH * scale) + "px" : "";
      if (scaledW > avail + 1) {
        stage.style.maxWidth = "none";
        board.style.overflowX = "auto";
      } else {
        stage.style.maxWidth = "";
        board.style.overflowX = "";
      }
    } else {
      stage.style.height = "";
      board.style.overflowX = "";
    }

    if (Math.abs(board.scrollLeft - prevBoardLeft) > 0.5) {
      board.scrollLeft = prevBoardLeft;
    }
    if (Math.abs(window.scrollY - prevScrollY) > 0.5) {
      instantScrollY(prevScrollY);
    }

    if (toggleBtn) {
      toggleBtn.setAttribute("aria-pressed", boardFitEnabled ? "true" : "false");
      if (!boardFitEnabled) {
        toggleBtn.textContent = "Zoom: 100%";
      } else if (scale < 0.995) {
        toggleBtn.textContent = "Fit (" + Math.round(scale * 100) + "%)";
      } else {
        toggleBtn.textContent = "Fit to width";
      }
    }
  }

  function observeBoardFit() {
    var board = document.getElementById("board");
    var tree = board ? board.querySelector(".tree") : null;
    if (typeof ResizeObserver === "function" && (board !== observedBoardEl || tree !== observedTreeEl)) {
      if (boardResizeObserver) {
        boardResizeObserver.disconnect();
        boardResizeObserver = null;
      }
      observedBoardEl = board;
      observedTreeEl = tree;
      if (board && tree) {
        var rafPending = false;
        boardResizeObserver = new ResizeObserver(function () {
          if (rafPending) {
            return;
          }
          rafPending = true;
          window.requestAnimationFrame(function () {
            rafPending = false;
            syncBoardFit();
          });
        });
        boardResizeObserver.observe(board);
        boardResizeObserver.observe(tree);
      }
    }
    syncBoardFit();
  }

  function bindBoardZoomToggle() {
    document.addEventListener("click", function (ev) {
      var btn = ev.target.closest("#board-zoom-toggle");
      if (!btn) {
        return;
      }
      boardFitEnabled = !boardFitEnabled;
      syncBoardFit();
    });
    window.addEventListener("resize", syncBoardFit);
  }

  bindToast();
  bindInspectorDialog();
  bindBoardDelegation();
  bindEscapeForMenus();
  bindAssistantDrawerToggle();
  bindAssistantAsyncUI();
  bindBoardZoomToggle();
  initTraceOnLoad();
  observeBoardFit();

  function reconcileFormControls(root) {
    if (!root || typeof root.querySelectorAll !== "function") {
      return;
    }
    root.querySelectorAll("input").forEach(function (input) {
      if (input.closest && input.closest("[hx-morph-skip]")) {
        return;
      }
      var type = (input.type || "").toLowerCase();
      if (type === "checkbox" || type === "radio") {
        input.checked = input.hasAttribute("checked");
      } else if (type !== "file") {
        var attrVal = input.getAttribute("value");
        var desired = attrVal === null ? "" : attrVal;
        if (input.value !== desired) {
          input.value = desired;
        }
      }
    });
    root.querySelectorAll("textarea").forEach(function (ta) {
      if (ta.closest && ta.closest("[hx-morph-skip]")) {
        return;
      }
      if (ta.value !== ta.defaultValue) {
        ta.value = ta.defaultValue;
      }
    });
    root.querySelectorAll("select").forEach(function (sel) {
      if (sel.closest && sel.closest("[hx-morph-skip]")) {
        return;
      }
      var anySelected = false;
      for (var i = 0; i < sel.options.length; i++) {
        var opt = sel.options[i];
        var shouldSelect = opt.hasAttribute("selected");
        opt.selected = shouldSelect;
        if (shouldSelect) {
          anySelected = true;
        }
      }
      if (!sel.multiple && !anySelected && sel.options.length > 0) {
        sel.selectedIndex = 0;
      }
    });
  }

  function captureBoardAnchor(source) {
    if (!source || typeof source.closest !== "function") {
      return { type: "none" };
    }
    var peg = source.closest(".peg[data-node-id]");
    if (peg) {
      return {
        type: "peg",
        nodeID: peg.getAttribute("data-node-id") || "",
        top: peg.getBoundingClientRect().top
      };
    }
    // Check .insert-slot before .lane because branch nodes sit inside a parent .lane.
    var insertSlot = source.closest(".insert-slot");
    if (insertSlot) {
      var tNode = insertSlot.closest(".t-node");
      var slotPeg = tNode ? tNode.querySelector(":scope > .peg[data-node-id]") : null;
      return {
        type: "insert",
        oldNodeID: slotPeg ? slotPeg.getAttribute("data-node-id") || "" : "",
        top: insertSlot.getBoundingClientRect().top
      };
    }
    var lane = source.closest(".lane[data-parent-id][data-branch-id]");
    if (lane) {
      return {
        type: "lane",
        parentID: lane.getAttribute("data-parent-id") || "",
        branchID: lane.getAttribute("data-branch-id") || "",
        top: lane.getBoundingClientRect().top
      };
    }
    return { type: "none" };
  }

  function captureBoardSwap(source) {
    var board = document.getElementById("board");
    var assistantPanel = document.getElementById("assistant-panel");
    var chuteDetails = document.getElementById("chute-details");
    var customEmailDetails = document.getElementById("custom-email-details");
    var safetyNoticesDetails = document.getElementById("safety-notices-details");
    var toggleEl = source && typeof source.closest === "function" ? source.closest(".peg-toggle") : null;
    var jumpLink = source && typeof source.closest === "function" ? source.closest("[data-jump-node]") : null;
    return {
      winY: window.scrollY,
      boardLeft: board ? board.scrollLeft : 0,
      assistantWasOpen: Boolean(assistantPanel && assistantPanel.open),
      chuteWasOpen: Boolean(chuteDetails && chuteDetails.open),
      customEmailWasOpen: Boolean(customEmailDetails && customEmailDetails.open),
      safetyNoticesWasOpen: Boolean(safetyNoticesDetails && safetyNoticesDetails.open),
      jumpNodeID: jumpLink ? jumpLink.getAttribute("data-jump-node") || "" : "",
      anchor: captureBoardAnchor(source),
      openerIsToggle: Boolean(toggleEl)
    };
  }

  function restoreBoardSwap(snapshot) {
    setAssistantDrawerOpen(snapshot.assistantWasOpen, false);
    if (snapshot.chuteWasOpen) {
      var chuteDetails = document.getElementById("chute-details");
      if (chuteDetails) {
        chuteDetails.open = true;
      }
    }
    if (snapshot.customEmailWasOpen) {
      var customEmailDetails = document.getElementById("custom-email-details");
      if (customEmailDetails) {
        customEmailDetails.open = true;
      }
    }
    if (snapshot.safetyNoticesWasOpen) {
      var safetyNoticesDetails = document.getElementById("safety-notices-details");
      if (safetyNoticesDetails) {
        safetyNoticesDetails.open = true;
      }
    }
    observeBoardFit();
    if (snapshot.jumpNodeID) {
      var jumpPeg = findPeg(snapshot.jumpNodeID);
      if (jumpPeg) {
        // Synchronous scroll prevents ResizeObserver board-fit updates from canceling smooth scrolling.
        if (typeof jumpPeg.scrollIntoView === "function") {
          jumpPeg.scrollIntoView({ block: "center", inline: "center", behavior: "auto" });
        }
        var jumpToggle = jumpPeg.querySelector(".peg-toggle");
        if (jumpToggle && typeof jumpToggle.focus === "function") {
          jumpToggle.focus({ preventScroll: true });
        }
        return;
      }
    }
    var board = document.getElementById("board");
    var maxY = Math.max(0, document.documentElement.scrollHeight - window.innerHeight);
    var desiredY = Math.min(maxY, Math.max(0, snapshot.winY));
    var newAnchor = null;
    if (snapshot.anchor.type === "peg") {
      newAnchor = findPeg(snapshot.anchor.nodeID);
    } else if (snapshot.anchor.type === "insert") {
      var openPeg = document.querySelector(".peg.is-open[data-node-id]");
      if (openPeg && openPeg.getAttribute("data-node-id") !== snapshot.anchor.oldNodeID) {
        newAnchor = openPeg;
      } else {
        newAnchor = findPeg(snapshot.anchor.oldNodeID);
      }
    } else if (snapshot.anchor.type === "lane") {
      newAnchor = findLane(snapshot.anchor.parentID, snapshot.anchor.branchID);
    }
    if (newAnchor) {
      var delta = newAnchor.getBoundingClientRect().top - snapshot.anchor.top;
      desiredY = Math.min(maxY, Math.max(0, window.scrollY + delta));
    }
    instantScrollY(desiredY);
    if (board) {
      board.scrollLeft = snapshot.boardLeft;
    }
    if (snapshot.openerIsToggle && newAnchor) {
      var restoredToggle = newAnchor.querySelector(".peg-toggle");
      if (restoredToggle && document.activeElement !== restoredToggle && typeof restoredToggle.focus === "function") {
        restoredToggle.focus({ preventScroll: true });
      }
    }
  }

  document.addEventListener("htmx:before:swap", function (ev) {
    var detail = ev && ev.detail;
    var ctx = detail && detail.ctx;
    var tasks = detail && detail.tasks;
    var swapTarget = (ctx && ctx.target) || (tasks && tasks[0] && tasks[0].target) || null;
    var isBoardSwap = Boolean(swapTarget && swapTarget.id === "board-fragment");
    var isJiraSwap = Boolean(swapTarget && swapTarget.id && swapTarget.id.indexOf("jira-editor-") === 0);
    if (!isBoardSwap && !isJiraSwap) {
      return;
    }

    var ct = ctx && ctx.response && ctx.response.headers && typeof ctx.response.headers.get === "function"
      ? (ctx.response.headers.get("content-type") || "")
      : "";
    var isHTML = ct.toLowerCase().indexOf("text/html") !== -1;
    var mainTask = null;
    if (tasks && tasks.length) {
      for (var i = 0; i < tasks.length; i++) {
        if (tasks[i] && tasks[i].type === "main") {
          mainTask = tasks[i];
          break;
        }
      }
      if (!mainTask) {
        mainTask = tasks[0];
      }
    }
    var expectedID = isBoardSwap
      ? "board-fragment"
      : (typeof CSS !== "undefined" && typeof CSS.escape === "function" ? CSS.escape(swapTarget.id) : swapTarget.id);
    var hasExpected = Boolean(
      mainTask &&
      mainTask.fragment &&
      typeof mainTask.fragment.querySelector === "function" &&
      mainTask.fragment.querySelector("#" + expectedID)
    );
    if (!isHTML || !hasExpected) {
      ev.preventDefault();
      if (isBoardSwap) {
        pendingBoardSwap = null;
      }
      if (ctx) {
        ctx._mcSwapBlocked = true;
      }
      var status = ctx && ctx.response ? ctx.response.status : 0;
      if (status === 403) {
        showToastMessage("Your session expired or the request was rejected (403). Reload the page and try again.", false);
      } else if (isJiraSwap) {
        if (status) {
          showToastMessage("Could not load Jira options (error " + status + "). Your current selection was kept.", false);
        } else {
          showToastMessage("Could not load Jira options. Your current selection was kept.", false);
        }
      } else if (status) {
        showToastMessage("Could not update the board (error " + status + "). Your current view was kept.", false);
      } else {
        showToastMessage("Could not update the board. Your current view was kept.", false);
      }
      return;
    }

    if (isJiraSwap) {
      return;
    }
    var source = (ctx && ctx.sourceElement) || (ev ? ev.target : null);
    pendingBoardSwap = captureBoardSwap(source);
  });

  document.addEventListener("htmx:after:swap", function (ev) {
    var detail = ev && ev.detail;
    var ctx = detail && detail.ctx;
    var swapTarget = (ctx && ctx.target) || (ev ? ev.target : null);
    if (!swapTarget) {
      return;
    }

    if (swapTarget.id === "board-fragment") {
      if (ctx) {
        ctx._mcBoardSwapped = true;
      }
      var snapshot = pendingBoardSwap;
      pendingBoardSwap = null;
      reconcileFormControls(swapTarget);
      bindToast();
      bindInspectorDialog();
      if (snapshot) {
        restoreBoardSwap(snapshot);
      } else {
        observeBoardFit();
      }
      initTraceOnLoad();
      resyncActivePathBin();
    } else if (swapTarget.id === "chute-section") {
      initTraceOnLoad();
    } else if (swapTarget.id === "assistant-panel") {
      var panel = document.getElementById("assistant-panel");
      if (panel && panel.open) {
        setAssistantDrawerOpen(true, false);
      }
      focusAssistantAfterSwap();
    }
  });

  document.addEventListener("htmx:finally:swap", function (ev) {
    var ctx = ev && ev.detail && ev.detail.ctx;
    if (!ctx || !ctx.target || ctx.target.id === "board-fragment") {
      pendingBoardSwap = null;
    }
  });
})();
