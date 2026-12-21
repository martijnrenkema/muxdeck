// The team editor only handles local sessions. Keep form inputs mounted
// while refreshing receipts, tasks and capacity on the open dashboard.
(() => {
  const box = $("#teams"), nav = $("#team-nav"), content = $("#team-content"),
    live = $("#team-live"), note = $("#team-note");
  $("#teams-btn").innerHTML = '<svg class="icon" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><circle cx="9" cy="8" r="4"/><path d="M2 21v-2a6 5 0 0 1 6-5h2a6 5 0 0 1 6 5v2M16 4a4 4 0 0 1 0 8m2 3q4 1 4 6"/></svg>';
  $("#teams .set-close").innerHTML = icon("x");
  $("#teams .set-close").onclick = () => box.close();
  box.addEventListener("keydown", e => e.stopPropagation());
  let data, selected = "", page = "team", timer, generation = 0, busy = false;
  const session = ref => lastSessions.find(s => s.ref === ref);
  const el = (tag, text, cls) => {
    const n = document.createElement(tag);
    if (text !== undefined) n.textContent = text;
    if (cls) n.className = cls;
    return n;
  };
  function button(label, fn, cls) {
    const b = el("button", label, cls);
    b.type = "button";
    b.onclick = fn;
    return b;
  }
  function select(label, options, value) {
    const n = el("select");
    n.setAttribute("aria-label", label);
    for (const [v, text] of options) n.add(new Option(text, v));
    if (value !== undefined) n.value = value;
    return n;
  }
  const row = (...nodes) => {
    const n = el("div", undefined, "team-row");
    n.append(...nodes);
    return n;
  };
  const hint = text => el("p", text, "team-hint");
  const current = () => data.teams?.find(t => t.id === selected);
  const who = m => session(m.ref)?.name || m.name + " (offline)";
  const when = ts => new Date(ts * 1000).toLocaleString([], {weekday:"short", hour:"2-digit", minute:"2-digit"});
  function quota(ref, reserve) {
    const c = data.capacity[ref];
    if (!c) return hint("No agent data");
    const line = el("div", undefined, "team-limits");
    for (const k of ["5h","7d"]) {
      const w = c.windows[k];
      const n = el("span", k + " · " + (w ? w.left + "% left · resets " + when(w.reset) + " · " + Math.max(0, Math.floor((Date.now()/1000 - w.observed)/60)) + "m ago" : "unknown"));
      if (w) {
        n.title = "Observed " + when(w.observed);
        if (w.left <= reserve) n.className = "low";
      }
      line.append(n);
    }
    return line;
  }
  async function load(redraw = true) {
    const id = ++generation;
    try {
      const d = await api("/api/teams");
      if (generation !== id || !box.open) return;
      const prev = data && current();
      data = d;
      if (redraw || prev?.revision !== current()?.revision) render();
      else refresh();
    } catch (e) { note.textContent = e.message; }
  }
  async function post(req) {
    if (busy) return;
    busy = true;
    note.textContent = "Saving…";
    try {
      const result = await api("/api/teams", {method:"POST", body:JSON.stringify(req)});
      note.textContent = result.messages?.length ? "Queued for " + result.messages.map(m => m.to).join(", ") : "Saved";
      if (req.kind === "save") { selected = result.team_id; page = "team"; }
      if (req.kind === "delete") { selected = ""; page = "team"; }
      await load();
      refreshSessions();
    } catch (e) { note.textContent = e.message; }
    finally { busy = false; }
  }
  function openPage(p) { page = p; note.textContent = ""; render(); }
  function render() {
    nav.replaceChildren(); content.replaceChildren(); live.replaceChildren();
    const teams = data.teams || [];
    if (!current()) selected = teams[0]?.id || "";
    const t = current();
    if (teams.length) {
      const pick = select("Team", teams.map(a => [a.id, a.name]), selected);
      pick.onchange = () => { selected = pick.value; openPage("team"); };
      nav.append(pick);
    }
    nav.append(button(page === "inbox" ? "Overview" : "Inbox", () => openPage(page === "inbox" ? "team" : "inbox")),
      button(page === "models" ? "Back" : "Models", () => openPage(page === "models" ? "team" : "models")),
      button("+ New team", () => openPage("new")));
    if (page === "models") return models();
    if (page === "edit" || page === "new") return edit(page === "edit" ? t : null);
    if (page === "inbox") {
      content.append(hint("All local messages · Sent confirms transport. Acknowledged means the agent confirmed receipt."));
    } else if (t) {
      const team = {id:t.id, revision:t.revision};
      content.append(row(el("strong", t.mode === "team" ? "Lead can assign" : "Manual assignment"),
        button("Edit team", () => openPage("edit")), button("Brief team", () => {
          if (confirm("Send roles and instructions to every member now?")) post({kind:"brief", team});
        })));
      content.append(hint("Auto selects a free member above " + t.reserve + "% in both windows. Limits are shared per provider. Data older than 30 minutes is unknown."));
      const kind = select("Action", [["assign","Assign"],["review","Review"],["message","Message"],["broadcast","Broadcast"]]);
      const target = select("Recipient", []);
      const skill = select("Skill", [["auto","Detect skill"],...skills]);
      const level = select("Difficulty", [["auto","Detect difficulty"],["normal","Normal"],["hard","Hard"],["extreme","Extreme"]]);
      const routing = row(skill, level);
      target.onchange = () => { routing.hidden = target.hidden || target.value !== "@auto"; };
      function options() {
        target.replaceChildren();
        const assign = ["assign","review"].includes(kind.value);
        if (assign) target.add(new Option("Auto","@auto"));
        target.hidden = kind.value === "broadcast";
        for (const m of t.members) {
          if (assign && (m.role === "lead" || (m.role === "reviewer" && kind.value !== "review"))) continue;
          if (session(m.ref)) target.add(new Option(who(m) + " · " + m.role, m.ref));
        }
        target.onchange();
      }
      kind.onchange = options; options();
      const text = el("textarea");
      text.maxLength = 1500; text.placeholder = "Task or message…"; text.rows = 2;
      const send = button("Send", () => {
        if (!text.value.trim()) { text.focus(); return; }
        if (kind.value === "broadcast" && !confirm("Send to the entire team?")) return;
        const c = data.capacity[target.value];
        if (["assign","review"].includes(kind.value) && c && Object.values(c.windows).some(w => w.left <= t.reserve) &&
            !confirm("This account is at or below reserve. Assign anyway?")) return;
        post({kind:kind.value, team, to:target.hidden ? "" : target.value, text:text.value, skill:skill.value, difficulty:level.value});
      }, "primary");
      content.append(row(kind,target,send), routing, text);
    } else {
      content.append(el("h3","Build a team"),hint("Choose a lead and existing agent sessions. Saving a team sends no prompts. Use Brief team when you want to tell them their roles."),
        button("Create team", () => openPage("new"), "primary"));
    }
    refresh();
  }
  const skills = [["coding","Coding"],["complex","Complex problems"],["debugging","Debugging"],["frontend","Frontend"],["writing","Writing"]];
  const metrics = {
    resolved: "SWE-bench · resolved %",
    intelligence: "Artificial Analysis · intelligence",
    multilingual: "Artificial Analysis · multilingual",
    ui_elo: "Design Arena · UI Elo"
  };
  async function models() {
    const panel = el("div", undefined, "model-panel");
    content.append(panel);
    const path = "/api/teams/models";
    let registry;
    try { registry = await api(path); }
    catch (e) { panel.append(hint(e.message)); return; }
    if (!panel.isConnected) return;
    if (registry.error) panel.append(hint(registry.error));
    panel.append(el("h3","Preferred models"),
      hint("Applies to all teams. The preferred version wins among available members above reserve. Leave a field blank to use benchmarks and quota."));
    const names = el("datalist"); names.id = "model-names";
    const active = Object.values(data.capacity).filter(c => c.model);
    const sources = Object.entries(registry.sources);
    const labels = new Set([...active.map(c => c.model), ...Object.values(registry.settings.preferred)]);
    for (const [,s] of sources) for (const r of s.results || []) labels.add(r.model);
    for (const label of [...labels].sort()) names.append(new Option(label,label));
    panel.append(names);
    const fields = skills.map(([key,label]) => {
      const field = el("input");
      field.setAttribute("list",names.id);
      field.setAttribute("aria-label",label + " model");
      field.maxLength = 120; field.placeholder = "Use benchmark";
      field.value = registry.settings.preferred[key] || "";
      const line = row(el("span",label),field);
      panel.append(line);
      return [key,field];
    });
    const save = button("Save preferences",async () => {
      const preferred = Object.fromEntries(fields.map(([k,f]) => [k,f.value.trim()]).filter(([,v]) => v));
      save.disabled = true;
      try {
        await api(path,{method:"POST",body:JSON.stringify({action:"save",settings:{revision:registry.settings.revision,preferred}})});
        if (!panel.isConnected) return;
        note.textContent = "Model preferences saved";
        await load();
      } catch (e) { note.textContent = e.message; save.disabled = false; }
    },"primary");
    panel.append(save,el("h3","Active versions"));
    for (const [label,c] of new Map(active.map(c => [c.model,c]))) {
      const values = Object.entries(c.scores || {}).map(([m,v]) => metrics[m] + " " + v);
      panel.append(el("strong",label),hint(values.join(" · ") || "No matching benchmark scores"));
    }
    if (!active.length) panel.append(hint("No models reported yet."));
    panel.append(el("h3","Benchmark sources"),
      hint("Coding and debugging use SWE-bench. Complex tasks use intelligence, frontend uses UI Elo and writing uses multilingual ability. Intelligence and multilingual scores are proxies for reasoning and writing quality. Scores missing for any candidate? Auto uses available quota."));
    if (!registry.configured) panel.append(hint("OpenRouter is optional. Save your API key on the server in ~/.config/muxdeck/openrouter.key (mode 600), then refresh. Only public rankings are requested."));
    for (const [source,s] of sources) {
      const count = new Set((s.results || []).map(x => x.model)).size;
      panel.append(el("strong",source),hint([
        count + " models", s.fetched && "fetched " + new Date(s.fetched).toLocaleString(),
        s.as_of && "data as of " + s.as_of,
        s.fetched && Date.now()-Date.parse(s.fetched)>7*86400000 && "stale · ignored",
        s.error
      ].filter(Boolean).join(" · ")));
      if (s.citation) panel.append(hint(s.citation));
      for (const key of Object.keys(metrics)) {
        const rows = (s.results || []).filter(r => r.metric === key).sort((a,b) => b.value-a.value);
        if (!rows.length) continue;
        const list = el("details");
        list.append(el("summary",metrics[key]));
        const shown = new Set();
        for (const r of rows) {
          if (shown.has(r.model)) continue;
          shown.add(r.model);
          list.append(row(el("span",r.model),hint(r.date || ""),el("strong",String(r.value))));
        }
        panel.append(list);
      }
    }
    const sync = button(registry.running ? "Updating… click to reload" : "Refresh scores",async () => {
      sync.disabled = true;
      try {
        if (!registry.running) {
          sync.textContent = "Updating…";
          await api(path,{method:"POST",body:JSON.stringify({action:"refresh"})});
        }
        if (panel.isConnected) await load();
      } catch (e) { note.textContent = e.message; sync.disabled = false; sync.textContent = "Refresh scores"; }
    });
    // Refreshing replaces this panel. Keep unsaved preference edits intact.
    fields.forEach(([,f]) => f.addEventListener("input",() => {sync.disabled = true;}));
    panel.append(sync,hint("Checked daily. Last successful downloads remain usable for seven days."));
  }
  function edit(t) {
    const name = el("input"); name.value = t?.name || ""; name.placeholder = "Team name"; name.maxLength = 60;
    const mode = select("Delegation", [["manual","Manual · only you assign"],["team","Team · lead can also assign"]],t?.mode || "manual");
    const reserve = el("input"); reserve.type = "number"; reserve.min = 0; reserve.max = 90; reserve.value = t?.reserve ?? 15;
    reserve.setAttribute("aria-label","Reserve percentage");
    content.append(row(name,mode),row(el("span","Reserve per account (%)"),reserve),
      hint("Choose one lead. Reviewers and advisors are instructed to report without editing. Changing roles does not change file permissions."));
    const members = new Map((t?.members || []).map(m => [m.ref,m]));
    const other = new Set((data.teams || []).filter(x => x.id !== t?.id).flatMap(x => x.members.map(m => m.ref)));
    for (const s of lastSessions) {
      if (s.ref && !other.has(s.ref) && !members.has(s.ref) && (s.agent || ["codex","claude","gemini"].includes(s.command))) members.set(s.ref,s);
    }
    const fields = [];
    for (const m of members.values()) {
      const role = select("Role for " + who(m), [["","Not on team"],["lead","Lead"],["developer","Developer"],["reviewer","Reviewer"],["advisor","Advisor"]],m.role || "");
      fields.push([m.ref,role]);
      content.append(row(el("strong",who(m)),role));
    }
    if (!members.size) content.append(hint("Start an agent in a local session first, or free a session from another team."));
    const buttons = row(button("Save team", () => {
      if (!name.value.trim()) { name.focus(); return; }
      if (!reserve.value || !reserve.checkValidity()) { reserve.focus(); return; }
      const roster = fields.filter(([,r]) => r.value).map(([ref,r]) => ({ref,role:r.value}));
      post({kind:"save",team:{id:t?.id,revision:t?.revision,name:name.value,mode:mode.value,reserve:+reserve.value,members:roster}});
    },"primary"), button("Back", () => openPage("team")));
    if (t) buttons.append(button("Delete team", () => {
      if (confirm("Remove this team? Terminal sessions will stay open.")) post({kind:"delete",team:t});
    },"low"));
    content.append(buttons);
  }
  function cancel(id) {
    if (confirm("Cancel this record and pending delivery? Work already started in a terminal will keep running.")) post({kind:"cancel",id});
  }
  function refresh() {
    if (page === "edit" || page === "new" || page === "models") return;
    const t = current();
    live.replaceChildren();
    if (page === "team") {
      if (!t) return;
      for (const m of [...t.members].sort((a,b) => Number(b.role === "lead") - Number(a.role === "lead"))) {
        const c = data.capacity[m.ref];
        const card = el("section");
        const title = row(el("strong",who(m)), el("span", m.role + (c ? " · " + c.agent : ""), "role"));
        if (session(m.ref)) title.append(button("Open", () => {box.close(); paneFor().attach(session(m.ref).name);}));
        card.append(title);
        if (c?.model) card.append(hint(c.model + (c.preferred ? " · preferred for " + Object.keys(c.preferred).join(", ") : "")));
        card.append(quota(m.ref,t.reserve));
        const task = data.tasks?.find(a => a.team === t.id && a.owner === m.ref && !["done","cancelled","failed"].includes(a.state));
        if (task) {
          card.append(row(el("strong",task.state + " · " + task.text),button("Cancel", () => cancel(task.id))));
          if (task.report) card.append(hint(task.report));
        }
        live.append(card);
      }
    }
    const messages = (data.messages || []).filter(m => page === "inbox" || m.team === selected).reverse();
    live.append(el("h3",page === "inbox" ? "Inbox" : "Recent activity"));
    if (!messages.length) live.append(hint("No messages yet."));
    for (const m of messages.slice(0,page === "inbox" ? 300 : 12)) {
      const card = el("section");
      const title = row(el("strong",m.from + " → " + m.to),el("span",m.kind + " · " + m.state,["failed","uncertain","blocked"].includes(m.state) ? "low" : "role"));
      if (m.state === "queued") title.append(button("Cancel", () => cancel(m.id)));
      card.append(title,el("p",m.text));
      if (m.routing) card.append(hint(m.routing));
      card.append(hint([new Date(m.added).toLocaleString(),m.via,m.reason,m.id].filter(Boolean).join(" · ")));
      live.append(card);
    }
  }
  $("#teams-btn").onclick = () => {
    box.showModal(); page = "team"; note.textContent = ""; load();
    timer = setInterval(() => { if (!document.hidden && !busy && page !== "edit" && page !== "new" && page !== "models") load(false); }, 4000);
  };
  box.onclose = () => { clearInterval(timer); generation++; };
})();
