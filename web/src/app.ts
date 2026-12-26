import type { InteractionAnswer, QuestionAnswer, Session } from "./gen/skid"
import { Wire, normalizeTitle, i64, str, w64 } from "./wire"
import { Drafts, NEW, checkSize, combined, type SessionDraft } from "./drafts"
import { Store, canSend, currentPrompt } from "./store"
import { accounts, finishedLabel, needsYou, projection, tree, type Branch } from "./fold"
import { Transcript, chrome, copySelection, readingPane } from "./transcript"
import { Diff } from "./diff"
import { element, renderMarkdown } from "./markdown"

const $ = (id: string) => document.getElementById(id)!
const button = (id: string) => $(id) as HTMLButtonElement
const dialog = (id: string) => $(id) as HTMLDialogElement
const input = (id: string) => $(id) as HTMLInputElement
const text = $("text") as HTMLTextAreaElement
const key = () => store.selectedId || NEW
const title = (s: Session) => s.title || s.cwd || str(s.sessionId)
function error(e: unknown) {
  $("error").textContent = String(e)
  $("error").hidden = false
}
$("error").onclick = () => { $("error").hidden = true }
function action(label: string, run: () => void) {
  const b = element("button", label)
  b.onclick = run
  return b
}

const wire = new Wire(str(document.documentElement.dataset.build), () => {
  disarmClose()
  if (drafts.hasVolatileFiles) dialog("update").showModal()
  else location.reload()
})
dialog("update").oncancel = e => e.preventDefault()
$("reload").onclick = () => location.reload()

const store: Store = new Store(wire, {
  render, transcript: () => transcript.schedule(), error,
  keys: () => drafts.entries.map(e => e.sessionId ?? ""),
  receipt: id => drafts.receipt(id), sync: id => drafts.sync(id).catch(error),
})
const drafts: Drafts = new Drafts(wire, {
  error, session: id => store.state.sessions.get(id),
  changed: () => { controls(); sidebar(); outbox() },
  loaded: () => store.hydrate().catch(error),
  select: id => navigate(id),
})
const transcript = new Transcript(store, $("transcript"), $("turns"), button("jump"), $("older"))
const diff = new Diff(wire, $("files"), $("patch"), path => navigate(store.selectedId, path))
document.addEventListener("copy", copySelection)

let patch = ""
function show(id: string, path: string) {
  delete document.body.dataset.drawer
  if (id !== store.selectedId) {
    transcript.switchSession()
    store.select(id)
  }
  patch = path
  $("transcript").hidden = $("composer").hidden = !!patch
  if (patch) $("jump").hidden = true
  $("patch").hidden = $("back").hidden = !patch
  $("outbox").hidePopover()
  render()
  transcript.schedule()
  if (store.connected) void diff.show(id, path)
}

function navigate(id: string, path = "") {
  if (id !== store.selectedId || patch !== path)
    history.pushState({ path }, "", "#" + encodeURIComponent(id || "new"))
  show(id, path)
}
function restoreLocation() {
  const hash = location.hash.slice(1)
  show(hash === "new" ? "" : hash, history.state?.path || "")
}
window.addEventListener("popstate", restoreLocation)
$("new").onclick = () => navigate("")
$("back").onclick = () => history.back()
$("browse").onclick = () => {
  document.body.dataset.drawer = "sidebar"
  usage()
}
$("inspect").onclick = () => { document.body.dataset.drawer = "inspector" }
for (const b of document.querySelectorAll<HTMLButtonElement>(".dismiss"))
  b.onclick = () => { delete document.body.dataset.drawer }
$("refresh").onclick = () => void diff.show(store.selectedId, patch)

function replaceList(list: HTMLElement, content: HTMLElement) {
  if (list.firstElementChild?.isEqualNode(content)) return
  const focus = list.contains(document.activeElement) ? (document.activeElement as HTMLElement).dataset.focus : undefined
  list.replaceChildren(content)
  if (focus) list.querySelector<HTMLElement>('[data-focus="' + CSS.escape(focus) + '"]')?.focus({ preventScroll: true })
}

function sidebar() {
  const filter = input("filter").value.toLowerCase()
  const pending = new Set(drafts.entries.map(e => e.sessionId || e.originatingKey))
  for (const [k, c] of drafts.composers) if (c.draft.text || c.files.length) pending.add(k)
  const { roots, needYouCount } = tree(store.state.sessions, pending)
  document.title = needYouCount ? "(" + needYouCount + ") skid" : "skid"
  $("need").dataset.active = String(needYouCount > 0)
  $("need").textContent = needYouCount + " need you"
  $("unsent").textContent = drafts.entries.length + [...drafts.composers.values()]
    .filter(c => c.draft.text || c.files.length).length + " unsent"
  const nav = $("sessions")
  const open = new Set([...nav.querySelectorAll("details[open]")].filter(el =>
    !el.querySelector(".selected") && !el.hasAttribute("data-filtered")).map(el => el.id))
  function group(parent: HTMLElement, nodes: Branch[], id: string) {
    const finished = nodes.filter(n => !n.pinned)
    const details = element("details")
    details.id = "finished-" + id
    details.open = open.has(details.id) || !!filter
    if (filter) details.dataset.filtered = ""
    const summary = element("summary", finishedLabel(finished))
    summary.dataset.focus = details.id
    details.append(summary)
    for (const node of nodes) {
      const s = node.session, sid = str(s.sessionId)
      const section = element("section")
      const row = action(title(s), () => navigate(sid))
      row.dataset.focus = row.dataset.id = sid
      row.classList.toggle("selected", store.selectedId === sid)
      if (needsYou(s)) row.append(element("small", "need you"))
      else if (s.lifecycle === "LIFECYCLE_ACTIVE") row.append(element("small", s.activeTurnId ? "working" : "live"))
      if (pending.has(sid)) row.append(element("small", "unsent"))
      section.append(row)
      if (node.children.length) group(section, node.children, sid)
      if (filter && !section.textContent?.toLowerCase().includes(filter)) continue
      if (node.pinned) parent.append(section)
      else {
        if (section.querySelector(".selected")) details.open = true
        details.append(section)
      }
    }
    if (details.childElementCount > 1) parent.append(details)
  }
  const list = element("div")
  group(list, roots, "")
  replaceList(nav, list)
}
input("filter").oninput = sidebar
$("need").onclick = () => {
  const ids = [...store.state.sessions.values()].filter(needsYou).map(s => s.sessionId!)
  if (ids.length) navigate(ids[(ids.indexOf(store.selectedId) + 1) % ids.length])
}

function outbox() {
  const box = $("outbox")
  const list = element("div")
  list.append(element("h2", "Unsent"))
  for (const [k, c] of drafts.composers) {
    if (!c.draft.text && !c.files.length) continue
    const draft = action(c.draft.text || c.files[0].filename, () => navigate(k === NEW ? "" : k))
    draft.dataset.focus = k
    list.append(draft)
  }
  for (const e of drafts.entries) {
    const row = element("section")
    row.dataset.status = e.status
    row.dataset.id = e.submissionId
    row.append(element("strong", e.status.replaceAll("_", " ")), element("p", e.payload.prompt),
      element("small", e.payload.attachments.map(f => f.filename).join(", ")), element("p", e.reason))
    for (const name of ["Retry", "Restore", "Dismiss"] as const) {
      if (name === "Retry" && e.status !== "interrupted" || name === "Restore" && e.status === "sending") continue
      const b = action(name, () => drafts.act(e.submissionId, name).catch(e => { box.hidePopover(); error(e) }))
      b.dataset.focus = e.submissionId + name
      b.disabled = name === "Retry" && !store.connected
      row.append(b)
    }
    list.append(row)
  }
  replaceList(box, list)
}

let tick: number | undefined
function usage() {
  clearTimeout(tick)
  const footer = $("usage"), ledger = $("ledger")
  footer.replaceChildren()
  ledger.replaceChildren()
  const all = accounts(store.state.hosts)
  let next = 60000
  for (const [key, account] of all) {
    const p = projection(store.state.usage.get(key)?.reading, Date.now())
    next = Math.min(next, p.nextUsageTickMs)
    const name = element("span", account.name)
    if (account.key === store.selected?.profileKey && account.provider === store.selected.provider) name.className = "chosen"
    const row = element("div", "", "account")
    const bar = element("span", p.blocked || (p.week ? "" : "—"), "bar")
    if (!p.blocked && p.week) {
      bar.classList.add("track")
      const fill = element("i")
      fill.style.width = p.week.width + "px"
      bar.append(fill)
      if (p.fable && (p.fable.short || !p.fable.percent)) {
        const line = element("b")
        line.style.width = (p.fable.width || 168) + "px"
        bar.append(line)
      }
      if (p.week.clock !== null) {
        const mark = element("em")
        mark.style.left = p.week.clock + "px"
        bar.append(mark)
      }
    }
    const readings = [p.week && "week " + p.week.percent + "% left", p.five && "5h " + p.five.percent + "% left",
      p.fable && "fable " + p.fable.percent + "% left", p.blocked,
      p.week?.pace != null && p.week.pace + "h pace"].filter(Boolean).join(" · ")
    row.title = account.name + " · " + (readings || "no reading")
    row.classList.toggle("stale", p.stale)
    row.append(name, bar)
    footer.append(row)
    const detail = element("p", row.title)
    if (p.age !== null) detail.append(element(p.stale ? "strong" : "span", " · " + p.age + "m ago"))
    ledger.append(detail)
  }
  if (!document.hidden && footer.clientWidth && all.length) tick = window.setTimeout(usage, next)
}
document.addEventListener("visibilitychange", () => { usage(); transcript.visibility() })

function choices(id: string, items: [string, string][], current?: string) {
  const select = $(id) as HTMLSelectElement
  if (current && !items.some(([v]) => v === current)) items.push([current, current])
  if (items.length !== select.length || items.some(([v, label], i) =>
      select.options[i].value !== v || select.options[i].text !== label))
    select.replaceChildren(...items.map(([v, label]) => new Option(label, v)))
  select.value = current ?? items[0]?.[0] ?? ""
}

function settings(d: SessionDraft, s?: Session) {
  const { hosts, sessions } = store.state
  if (!store.selectedId) {
    choices("hostId", [...hosts].map(([id, h]) => [id, id + (h.online ? "" : " · offline")]), d.hostId)
    const profiles = hosts.get(input("hostId").value)?.profiles ?? []
    const labels = accounts(hosts)
    choices("profileKey", labels.flatMap(([, a]) => {
      const p = profiles.find(p => p.key === a.key && p.provider === a.provider)
      return p ? [[a.key, a.name + (p.unavailableReason ? " · " + p.unavailableReason : "")] as [string, string]] : []
    }), d.profileKey)
    choices("parentId", [["", "No parent"], ...[...sessions].map(([id, s]): [string, string] => [id, title(s)])], str(d.parentId))
    for (const k of ["cwd", "manualTitle"] as const) if (input(k).value !== str(d[k])) input(k).value = str(d[k])
  }
  const host = hosts.get(s?.hostId || input("hostId").value)
  const profile = host?.profiles?.find(p => p.key === (s?.profileKey || input("profileKey").value))
  const models = profile?.models ?? []
  const model = models.find(m => m.id === (d.model || s?.model)) || models.find(m => m.isDefault)
  choices("model", [["", s?.model || "Default model"], ...models.map((m): [string, string] =>
    [str(m.id), m.label || str(m.id)])], str(d.model))
  choices("effort", [["", s?.effort || "Effort"], ...model?.efforts?.map((e): [string, string] => [e, e]) ?? []], str(d.effort))
}

function controls() {
  const { draft, files, claiming } = drafts.get(key())
  if (text.value !== draft.text) text.value = draft.text
  settings(draft, store.selected)
  $("target").hidden = !!store.selectedId
  $("uploads").replaceChildren(...files.map(f => action(f.filename + " ×", () => {
    const c = drafts.get(key())
    c.files = c.files.filter(file => file !== f)
    render()
  })))
  button("send").disabled = !store.connected || wire.halted || !!claiming ||
    !!store.selectedId && (!store.selected || !canSend(store.selected))
}
text.oninput = () => drafts.edit(key(), { text: text.value })
for (const k of ["hostId", "profileKey", "cwd", "manualTitle", "parentId", "model", "effort"]) {
  input(k).oninput = () => {
    const change: Partial<SessionDraft> = { [k]: input(k).value || undefined }
    if (k === "hostId") Object.assign(change, { profileKey: undefined })
    if (k === "hostId" || k === "profileKey") change.model = undefined
    if (["hostId", "profileKey", "model"].includes(k)) change.effort = undefined
    drafts.edit(key(), change)
  }
}
$("attach").onclick = () => input("picker").click()
input("picker").onchange = () => {
  void stageFiles([...input("picker").files!])
  input("picker").value = ""
}
async function stageFiles(files: File[], items?: DataTransferItemList) {
  const c = drafts.get(key())
  try {
    if (items && [...items].some(item => item.webkitGetAsEntry?.()?.isDirectory)) throw Error("Choose regular files")
    checkSize(c.files, files)
    const more = await Promise.all(files.map(async f => ({
      id: crypto.randomUUID(), mimeType: f.type, data: new Uint8Array(await f.arrayBuffer()),
      filename: normalizeTitle(f.name.replace(/[/\\]/g, "")) || (f.type.startsWith("image/") ? "image.png" : "attachment"),
    })))
    c.files = combined(c.files, more)
    render()
  } catch (e) { error(e) }
}
function onDrag(e: DragEvent) {
  const data = e.dataTransfer
  if (!data || !Array.from(data.types).includes("Files")) return
  e.preventDefault()
  const allowed = !patch && !wire.halted && !document.querySelector("dialog[open]")
  data.dropEffect = allowed ? "copy" : "none"
  if (allowed && e.type === "drop") void stageFiles([...data.files], data.items)
}
for (const t of ["dragenter", "dragover", "drop"] as const) window.addEventListener(t, onDrag)
text.onpaste = e => {
  const data = e.clipboardData
  if (!data?.files.length || data.getData("text/plain")) return
  e.preventDefault()
  if (!patch && !wire.halted) void stageFiles([...data.files], data.items)
}
$("send").onclick = () => {
  const { cwd, parentId, manualTitle } = drafts.get(key()).draft
  const target = store.selectedId ? { session: store.selectedId } :
    { new: { hostId: input("hostId").value, profileKey: input("profileKey").value, cwd, parentId, manualTitle } }
  drafts.send(key(), target).catch(error)
}
$("older").onclick = () => store.older().catch(error)

const dock = $("dock")
let dockKey = ""
let mountedAt = 0
let answering = false
function interaction() {
  const e = store.pendingInteraction, ask = e?.interactionOpened
  const id = ask && currentPrompt(store.selected, e) ?
    JSON.stringify([e.sessionId, e.run, e.seq, ask.providerRequestId]) : ""
  if (id !== dockKey) {
    if (dock.contains(document.activeElement)) dock.focus()
    dockKey = id
    answering = false
    dock.replaceChildren()
    if (!ask || !id) return
    const answer = (value: InteractionAnswer) => {
      if (id !== dockKey || performance.now() - mountedAt < 400 || answering ||
          !store.connected || wire.halted || !currentPrompt(store.selected, e)) return
      if (dock.contains(document.activeElement)) dock.focus()
      answering = true
      interaction()
      wire.call("Answer", { sessionId: e.sessionId, requestId: ask.providerRequestId, answer: value })
        .catch(err => { if (id === dockKey) { answering = false; interaction(); error(err) } })
    }
    if (ask.permission) {
      const p = ask.permission
      dock.append(element("strong", p.toolName), element("p", p.summary), element("pre", p.rawInputJson))
      for (const o of p.options ?? [])
        dock.append(action(o.label || str(o.optionId), () => answer({ permissionOptionId: o.optionId })))
    }
    if (ask.planExit) {
      renderMarkdown(dock, str(ask.planExit.planMarkdown))
      dock.append(action("Approve plan", () => answer({ approvePlan: true })))
    }
    if (ask.question) {
      renderMarkdown(dock, str(ask.question.message))
      const fields = (ask.question.items ?? []).map((item, i) => {
        const group = element("fieldset")
        group.append(element("legend", item.prompt || item.header))
        const choices = (item.options ?? []).map(o => {
          const label = element("label")
          const choice = element("input")
          choice.type = item.multiSelect ? "checkbox" : "radio"
          choice.name = "question-" + i
          choice.value = str(o.value)
          label.append(choice, o.label || choice.value, o.description ? " · " + o.description : "")
          group.append(label)
          return choice
        })
        const other = element("input")
        other.type = item.secret ? "password" : "text"
        other.autocomplete = "off"
        other.placeholder = choices.length ? "Other" : "Your answer"
        if (item.allowOther || !choices.length) group.append(other)
        dock.append(group)
        return (): [string, QuestionAnswer] => [str(item.id), {
          selectedOptionIds: choices.filter(c => c.checked).map(c => c.value), otherText: other.value || undefined,
        }]
      })
      if (fields.length) {
        const submit = action("Answer", () => answer({ questionAnswers: { answers: Object.fromEntries(fields.map(f => f())) } }))
        submit.id = "answer"
        dock.append(submit)
      }
    }
    dock.append(action("Cancel", () => answer({ cancel: true })))
    mountedAt = performance.now()
  }
  for (const b of dock.querySelectorAll("button")) b.disabled = answering || !store.connected || wire.halted
}

const titleInput = input("titleInput"), close = button("close")
let renaming: { sessionId: string, original: string } | null = null
let armedClose: { sessionId: string, childCount: number, ackThrough: bigint, timer: number } | null = null

function disarmClose() {
  clearTimeout(armedClose?.timer)
  armedClose = null
  close.textContent = "Close"
  delete close.dataset.armed
  $("closeNote").hidden = true
}
function closeScope(sessionId: string) {
  const sessions = store.state.sessions, subtree = new Set([sessionId])
  let ackThrough = 0n
  for (const id of subtree) {
    const seq = i64(sessions.get(id)?.attentionSeq)
    if (seq > ackThrough) ackThrough = seq
    for (const child of sessions.values()) if (child.parentId === id) subtree.add(child.sessionId!)
  }
  return { sessionId, childCount: subtree.size - 1, ackThrough }
}
function heading() {
  const s = store.selected, disabled = !s || !!patch || !store.connected || wire.halted
  if (armedClose && (disabled || armedClose.sessionId !== s?.sessionId ||
      closeScope(armedClose.sessionId).childCount !== armedClose.childCount)) disarmClose()
  if (patch || renaming?.sessionId !== s?.sessionId) renaming = null
  button("title").disabled = button("rename").disabled = close.disabled = disabled
  close.hidden = !s || !!patch
  $("title").hidden = !!renaming
  titleInput.hidden = !renaming
  $("title").textContent = patch || (s ? title(s) : store.selectedId || "New session")
  const crumbs = $("crumbs"), seen = new Set([s?.sessionId]), nodes: HTMLElement[] = []
  for (let id = s?.parentId; !patch && id && !seen.has(id);) {
    const parent = store.state.sessions.get(id)
    if (!parent) break
    seen.add(id)
    const crumb = action(title(parent), () => navigate(parent.sessionId!))
    crumb.className = "crumb"
    crumb.dataset.id = id
    if (nodes.length) nodes.push(chrome(element("span", "/")))
    nodes.push(crumb)
    id = parent.parentId
  }
  crumbs.hidden = !nodes.length
  if (crumbs.childElementCount !== nodes.length || nodes.some((n, i) => !n.isEqualNode(crumbs.children[i])))
    crumbs.replaceChildren(...nodes)
}
$("title").onclick = $("rename").onclick = () => {
  const s = store.selected
  if (!s || patch || !store.connected || wire.halted) return
  disarmClose()
  delete document.body.dataset.drawer
  renaming = { sessionId: s.sessionId!, original: str(s.title) }
  titleInput.defaultValue = titleInput.value = renaming.original
  titleInput.placeholder = title(s)
  heading()
  titleInput.focus()
  titleInput.select()
}
function settleRename() {
  if (!renaming) return
  const r = renaming
  renaming = null
  heading()
  if (!store.connected || wire.halted || titleInput.value === r.original) return
  const next = normalizeTitle(titleInput.value)
  if (next !== r.original) wire.call("Rename", { sessionId: r.sessionId, manualTitle: next }).catch(error)
}
titleInput.onblur = e => {
  if (!renaming || (!e.relatedTarget && (!document.hasFocus() || document.hidden))) return
  settleRename()
}
close.onclick = () => {
  const id = store.selected?.sessionId
  if (!id || patch || !store.connected || wire.halted) return disarmClose()
  const scope = closeScope(id)
  if (armedClose) {
    const { sessionId, childCount, ackThrough } = armedClose
    disarmClose()
    if (id === sessionId && childCount === scope.childCount)
      wire.call("Close", { sessionId, includeChildren: childCount > 0, ackThrough: w64(ackThrough) }).catch(error)
    return
  }
  renaming = null
  delete document.body.dataset.drawer
  armedClose = { ...scope, timer: window.setTimeout(disarmClose, 4000) }
  heading()
  close.dataset.armed = "true"
  close.textContent = "Confirm"
  $("closeNote").textContent = "close? stops session" + (scope.childCount ? " and all descendants (" + scope.childCount + "+)" : "") +
    " even if newly woken · confirm or Esc"
  $("closeNote").hidden = false
}
document.addEventListener("pointerdown", e => {
  if (renaming && !titleInput.contains(e.target as Node)) settleRename()
  if (armedClose && !close.contains(e.target as Node)) disarmClose()
})
$("stop").onclick = () => {
  const s = store.selected
  if (!s || !store.connected || s.lifecycle !== "LIFECYCLE_ACTIVE") return
  if (!s.nativeId) wire.call("Close", { sessionId: s.sessionId }).catch(error)
  else if (s.activeTurnId || s.unconfirmedSubmissionId)
    wire.call("Cancel", { sessionId: s.sessionId, turnId: s.activeTurnId }).catch(error)
}

document.addEventListener("keydown", e => {
  const mod = e.metaKey || e.ctrlKey, closing = mod && e.shiftKey && e.code === "Period"
  const confirmKey = e.target === close && (e.key === "Enter" || e.key === " ")
  if (e.repeat && confirmKey) return e.preventDefault()
  if (e.isComposing || document.querySelector("dialog[open], :popover-open")) return
  if (e.key === "Escape") {
    e.preventDefault()
    e.stopPropagation()
    if (renaming) { renaming = null; heading(); $("title").focus() }
    else if (armedClose) disarmClose()
    else if (document.body.dataset.drawer) delete document.body.dataset.drawer
    else if (patch) history.back()
    return
  }
  if (armedClose && !closing && !confirmKey && !["Control", "Meta", "Shift", "Alt"].includes(e.key)) disarmClose()
  if (e.repeat) return
  if (e.target === titleInput && renaming) {
    if (e.key === "Tab") return settleRename()
    if (e.key === "Enter") {
      e.preventDefault()
      if (!store.connected) return error("Disconnected")
      settleRename()
      return $("title").focus()
    }
  }
  if (mod && e.key.toLowerCase() === "a" && !(e.target instanceof Element && e.target.closest("input,textarea,select"))) {
    getSelection()?.selectAllChildren(readingPane())
  } else if (mod && e.key === "Enter") {
    if (dock.contains(e.target as Node)) button("answer")?.click()
    else if (e.target === text) button("send").click()
  } else if (mod && e.code === "Period") button(e.shiftKey ? "close" : "stop").click()
  else if (mod && e.key === "k") {
    document.body.dataset.drawer = "sidebar"
    input("filter").focus()
  } else return
  e.preventDefault()
})

function render() {
  const s = store.selected
  if (store.connected && document.body.dataset.connected !== "true") void diff.show(store.selectedId, patch)
  document.body.dataset.connected = String(store.connected)
  heading()
  $("metadata").textContent = s ? [String(s.lifecycle).replace("LIFECYCLE_", "").toLowerCase(),
    s.hostId, s.profileKey, s.cwd, s.model, s.effort,
    i64(s.contextSize) ? i64(s.contextUsed) + " / " + i64(s.contextSize) + " tokens" : ""].filter(Boolean).join("\n") : ""
  for (const id of ["refresh", "stop", "older"])
    button(id).disabled = !s || !store.connected || wire.halted || id === "older" && store.paging
  $("stop").hidden = !s || s.lifecycle !== "LIFECYCLE_ACTIVE" || !!s.nativeId && !s.activeTurnId && !s.unconfirmedSubmissionId
  sidebar()
  usage()
  controls()
  interaction()
  outbox()
}

function resize() {
  const vv = window.visualViewport
  document.documentElement.style.setProperty("--vvh", (vv ? vv.height * vv.scale : innerHeight) + "px")
  if (!vv || vv.scale === 1) window.scrollTo(0, 0)
  transcript.schedule()
  usage()
}
window.visualViewport?.addEventListener("resize", resize)
resize()
restoreLocation()
void store.watch()
