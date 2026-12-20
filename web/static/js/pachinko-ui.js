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
  var activePathBin = "";
  var lastDialogOpener = null;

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

  function applyTraceUpTo(count, finalize) {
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
            binEl.classList.add("is-landing", "is-bump");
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

  function toggleBinPath(binName) {
    var board = document.getElementById("board");
    if (!board) {
      return;
    }
    if (activePathBin === binName) {
      activePathBin = "";
    } else {
      activePathBin = binName;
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

  function bindChuteToggle() {
    var toggle = document.getElementById("chute-toggle");
    var body = document.getElementById("chute-body");
    if (!toggle || !body || toggle.tagName === "SUMMARY") {
      return;
    }
    toggle.addEventListener("click", function () {
      var expanded = toggle.getAttribute("aria-expanded") === "true";
      toggle.setAttribute("aria-expanded", expanded ? "false" : "true");
      body.hidden = expanded;
    });
  }

  function bindTemplateAutoSubmit() {
    var sel = document.getElementById("template-select");
    var form = document.getElementById("template-form");
    if (!sel || !form) {
      return;
    }
    sel.addEventListener("change", function () {
      if (!sel.value) {
        return;
      }
      if (typeof form.requestSubmit === "function") {
        form.requestSubmit();
      } else {
        form.submit();
      }
    });
  }

  function bindToast() {
    var toast = document.getElementById("toast");
    if (!toast) {
      return;
    }
    var dismiss = toast.querySelector("[data-dismiss-toast]");
    if (dismiss) {
      dismiss.addEventListener("click", function () {
        toast.hidden = true;
      });
    }
    if (!toast.hidden && toast.dataset.autoDismiss === "true") {
      window.setTimeout(function () {
        toast.hidden = true;
      }, 5000);
    }
  }

  function upgradeOpenDialogs() {
    document.querySelectorAll('dialog[data-open="true"]').forEach(function (dialog) {
      if (typeof dialog.showModal === "function") {
        if (dialog.open) {
          dialog.close();
        }
        dialog.removeAttribute("open");
        dialog.showModal();
      }
      dialog.addEventListener("click", function (ev) {
        if (ev.target === dialog) {
          dialog.close();
        }
      });
    });
  }

  function bindInspectorDialog() {
    upgradeOpenDialogs();
    var dialog = document.getElementById("inspector");
    if (!dialog || typeof dialog.showModal !== "function") {
      return;
    }

    var closeBtn = document.getElementById("inspector-close");
    if (closeBtn) {
      closeBtn.addEventListener("click", function () {
        dialog.close();
      });
    }
    dialog.addEventListener("close", function () {
      if (lastDialogOpener && typeof lastDialogOpener.focus === "function") {
        lastDialogOpener.focus();
      } else {
        var traceHeading = document.getElementById("trace-heading");
        if (traceHeading) {
          traceHeading.focus();
        }
      }
    });
  }

  function bindBoardDelegation() {
    document.addEventListener("click", function (ev) {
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
          if (!dialog.open) {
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
    listEl.appendChild(li);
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
    var trace = document.getElementById("trace");
    if (!trace) {
      return;
    }
    var steps = document.querySelectorAll(".trace-step[data-step-node]");
    if (steps.length === 0) {
      return;
    }
    if (trace.dataset.autoAnimate === "true") {
      animateTrace();
    } else {
      var shown = parseInt(trace.dataset.shown || String(steps.length), 10);
      if (isNaN(shown) || shown <= 0) {
        shown = steps.length;
      }
      applyTraceUpTo(shown, shown >= steps.length);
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
          sum.focus();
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

  function showAssistantOptimisticThinking(form) {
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
    Array.prototype.slice.call(panel.querySelectorAll('button[type="submit"]')).forEach(function (btn) {
      btn.disabled = true;
    });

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
    var applyBtn = panel.querySelector('.assistant-proposal button[type="submit"]');
    if (applyBtn && typeof applyBtn.focus === "function") {
      applyBtn.focus();
      return;
    }
    var composeInput = document.getElementById("assistant-prompt");
    if (composeInput && typeof composeInput.focus === "function") {
      composeInput.focus();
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
        promptInput.focus();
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

  function showChuteOptimisticThinking(form) {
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

    Array.prototype.slice.call(chute.querySelectorAll('button[type="submit"]')).forEach(function (btn) {
      btn.disabled = true;
    });
  }

  function showCoachOptimisticThinking(form) {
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

    Array.prototype.slice.call(form.querySelectorAll('button[type="submit"]')).forEach(function (btn) {
      btn.disabled = true;
    });
  }

  function bindAssistantAsyncUI() {
    document.addEventListener("htmx:before:request", function (ev) {
      var source = (ev.detail && ev.detail.elt) || ev.target;
      var astForm = source && source.closest ? source.closest(".assistant-async-form") : null;
      if (astForm) {
        showAssistantOptimisticThinking(astForm);
        return;
      }
      var chuteForm = source && source.closest ? source.closest(".chute-async-form") : null;
      if (chuteForm) {
        showChuteOptimisticThinking(chuteForm);
        return;
      }
      var coachForm = source && source.closest ? source.closest(".coach-async-form") : null;
      if (coachForm) {
        showCoachOptimisticThinking(coachForm);
      }
    });

    function cleanupAsyncThinking(ev) {
      var source = (ev.detail && ev.detail.elt) || (ev.detail && ev.detail.ctx && ev.detail.ctx.sourceElement) || ev.target;
      var panel = document.getElementById("assistant-panel");
      if (panel && (!source || panel.contains(source))) {
        Array.prototype.slice.call(panel.querySelectorAll(".assistant-turn--thinking")).forEach(function (el) {
          el.remove();
        });
        Array.prototype.slice.call(panel.querySelectorAll('button[type="submit"]')).forEach(function (btn) {
          btn.disabled = false;
        });
        if (ev.type === "htmx:response:error" || ev.type === "htmx:error") {
          focusAssistantAfterSwap();
        }
      }
      var chute = document.getElementById("chute-section");
      if (chute && (!source || chute.contains(source))) {
        Array.prototype.slice.call(chute.querySelectorAll(".chute-thinking-notice")).forEach(function (el) {
          el.remove();
        });
        Array.prototype.slice.call(chute.querySelectorAll('button[type="submit"]')).forEach(function (btn) {
          btn.disabled = false;
        });
      }
      var coachForm = source && source.closest ? source.closest(".coach-async-form") : null;
      if (coachForm) {
        Array.prototype.slice.call(coachForm.querySelectorAll(".coach-thinking-notice")).forEach(function (el) {
          el.remove();
        });
        Array.prototype.slice.call(coachForm.querySelectorAll('button[type="submit"]')).forEach(function (btn) {
          btn.disabled = false;
        });
      }
    }

    document.addEventListener("htmx:response:error", cleanupAsyncThinking);
    document.addEventListener("htmx:error", cleanupAsyncThinking);
    document.addEventListener("htmx:finally:request", function (ev) {
      var ctx = ev.detail && ev.detail.ctx;
      if (!ctx || ctx.status !== "swapped") {
        cleanupAsyncThinking(ev);
      }
    });
  }

  var boardFitEnabled = true;
  var boardResizeObserver = null;

  function syncBoardFit() {
    var board = document.getElementById("board");
    var stage = document.getElementById("board-fit-stage");
    var tree = stage ? stage.querySelector(".tree") : null;
    var toggleBtn = document.getElementById("board-zoom-toggle");
    if (!board || !stage || !tree) {
      return;
    }

    var desktop = window.matchMedia && window.matchMedia("(min-width: 47.5rem)").matches;
    tree.style.transform = "";
    stage.style.width = "";
    stage.style.height = "";
    stage.style.maxWidth = "";
    board.style.overflowX = "";

    if (!desktop) {
      board.classList.remove("is-fit-mode");
      if (toggleBtn) {
        toggleBtn.setAttribute("aria-pressed", boardFitEnabled ? "true" : "false");
        toggleBtn.textContent = boardFitEnabled ? "Fit to width" : "Zoom: 100%";
      }
      return;
    }

    board.classList.toggle("is-fit-mode", boardFitEnabled);

    var avail = Math.max(200, board.clientWidth - 16);
    var naturalW = tree.scrollWidth;
    var naturalH = tree.scrollHeight;
    var scale = 1;

    if (boardFitEnabled && naturalW > avail + 1) {
      scale = Math.max(0.45, avail / naturalW);
      var scaledW = Math.ceil(naturalW * scale);
      tree.style.transform = "scale(" + scale.toFixed(4) + ")";
      stage.style.width = scaledW + "px";
      stage.style.height = Math.ceil(naturalH * scale) + "px";
      if (scaledW > avail + 1) {
        stage.style.maxWidth = "none";
        board.style.overflowX = "auto";
      }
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
    if (boardResizeObserver) {
      boardResizeObserver.disconnect();
      boardResizeObserver = null;
    }
    if (typeof ResizeObserver === "function") {
      var board = document.getElementById("board");
      var tree = board ? board.querySelector(".tree") : null;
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

  bindChuteToggle();
  bindTemplateAutoSubmit();
  bindToast();
  bindInspectorDialog();
  bindBoardDelegation();
  bindEscapeForMenus();
  bindAssistantDrawerToggle();
  bindAssistantAsyncUI();
  bindBoardZoomToggle();
  initTraceOnLoad();
  observeBoardFit();

  document.addEventListener("htmx:after:swap", function (ev) {
    bindTemplateAutoSubmit();
    bindToast();
    bindInspectorDialog();
    initTraceOnLoad();
    observeBoardFit();
    var target = (ev.detail && ev.detail.target) || ev.target;
    if (target && (target.id === "assistant-panel" || (target.querySelector && target.querySelector("#assistant-panel")))) {
      var panel = document.getElementById("assistant-panel");
      if (panel && panel.open) {
        setAssistantDrawerOpen(true, false);
      }
      focusAssistantAfterSwap();
    }
  });
})();
