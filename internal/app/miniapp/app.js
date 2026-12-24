"use strict"

const select = selector => document.querySelector(selector)
const telegram = window.Telegram?.WebApp
const compact = matchMedia("(max-width: 760px)")
const query = select("#query")
const modal = select("dialog")
const results = select("#results")
const detail = select("#detail")
const jobs = select("#jobs")
const escapeText = value => String(value ?? "").replace(/[&<>"']/g, char => ({
  "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;"
})[char])
const icon = name => `<svg class="icon" aria-hidden="true"><use href="#${name}"/></svg>`
const artwork = (card, size) => escapeText(card.cover.replace(/\/480x480(?=[^/]*$)/, `/${size}x${size}`))
// Links to covers, also the saved ones, are for 480 px. "small" is for places
// that never show more than 64 px. "results" are that small on wide screens,
// but fill a grid on phones, so there the browser picks the file.
const cover = (card, layout = "large") => {
  const source = !card.cover ? "" : layout === "small" ? `src="${artwork(card, 160)}"` :
    `src="${artwork(card, 480)}"` + (layout === "results" ?
      ` srcset="${artwork(card, 160)} 160w, ${artwork(card, 480)} 480w" sizes="(max-width: 760px) 50vw, 64px"` : "")
  return `<img ${source} loading="lazy" alt="" width="96" height="96">`
}
const info = (title, subtitle) => `<span class="info"><strong>${escapeText(title)}</strong><small>${escapeText(subtitle)}</small></span>`
const empty = (message, action, label = "重试") => `<div class="empty">${icon("disc")}<p>${escapeText(message)}</p>
  ${action ? `<button class="secondary" data-action="${action}">${label}</button>` : ""}</div>`
const settingsText = options => `${options.format.toUpperCase()} · ${options.delivery === "zip" ? "ZIP 打包" : "逐首发送"}`
const selections = new Map()
const pending = new Map()
const busyTasks = new Set()
const mobileBar = `<div class="mobile-bar"><button class="round" data-action="back" aria-label="返回列表">${icon("chevron")}</button>专辑</div>`
let token = ""
let account
let page = "login"
let pageVersion = 0
let kind = "album"
let artist = null
let fromSubscriptions = false
let subscriptions = []
const updatingArtists = new Set()
let cards = []
let album
let selected
let activeCard
let catalogVersion = 0
let detailVersion = 0
let searchTimer
let toastTimer
let previousScroll = 0
let tasks = []
let taskVersion = 0
let pollTimer
let hasMoreTasks = false
let taskOffset = 0
let taskSource = "all"
let linkedTask = new URLSearchParams(location.search).get("task")

function notify(message) {
  const toast = select("#toast")
  toast.textContent = message
  toast.classList.add("visible")
  clearTimeout(toastTimer)
  toastTimer = setTimeout(() => toast.classList.remove("visible"), 3200)
}

function setTheme(dark) {
  document.documentElement.dataset.theme = dark ? "dark" : "light"
  select("#theme").innerHTML = icon(dark ? "sun" : "moon")
  select("#theme").setAttribute("aria-label", `切换到${dark ? "浅" : "深"}色`)
}

function loggedOut(message) {
  token = ""
  clearTimeout(searchTimer)
  clearTimeout(pollTimer)
  catalogVersion++
  detailVersion++
  taskVersion++
  modal.close()
  showPage("login")
  select("#login").innerHTML = `${icon("plane")}<strong>从 Telegram 打开声屿</strong><p>${escapeText(message)}</p>`
}

async function api(path, method = "GET", data, key) {
  const headers = {}
  if (token) headers.Authorization = `Bearer ${token}`
  if (data) headers["Content-Type"] = "application/json"
  if (key) headers["Idempotency-Key"] = key
  const controller = new AbortController()
  const timeout = setTimeout(() => controller.abort(), 30000)
  let response, body
  try {
    response = await fetch(`/api/v1/${path}`, {method, headers, body: JSON.stringify(data), signal: controller.signal})
    body = await response.json()
  } catch {
    throw new Error(key ? "未收到回执，请先查看任务。再次提交相同选择会沿用本次请求。" : "网络连接失败，请重试。")
  } finally {
    clearTimeout(timeout)
  }
  if (!response.ok) {
    const message = body.error || "请求失败，请稍后重试。"
    if (response.status === 401 || body.code === "access_denied") loggedOut(message)
    throw new Error(message)
  }
  return body
}

function updateBack() {
  const back = telegram?.BackButton
  if (!back) return
  if (modal.open || (page !== "login" && (page !== "discover" || document.body.classList.contains("expanded") || artist))) back.show()
  else back.hide()
}

function goBack() {
  if (modal.open) return modal.close()
  if (page === "subscriptions" || page === "dashboard") return showPage("profile")
  if (page !== "discover") return showPage("discover")
  if (document.body.classList.contains("expanded")) {
    document.body.classList.remove("expanded")
    window.scrollTo(0, previousScroll)
    select(".result.active")?.focus({preventScroll: true})
    updateBack()
  } else if (artist) {
    return leaveArtist()
  }
}

function leaveArtist() {
  artist = null
  if (fromSubscriptions) {
    fromSubscriptions = false
    catalogVersion++
    detailVersion++
    album = activeCard = null
    cards = []
    detail.hidden = true
    results.replaceChildren()
    return showPage("subscriptions")
  }
  if (/^https?:/i.test(query.value)) query.value = ""
  return browse()
}

function showPage(name) {
  if (!token && name !== "login") return
  pageVersion++
  page = name
  const current = ["subscriptions", "dashboard"].includes(name) ? "profile" : name
  document.body.classList.remove("expanded")
  select("nav").hidden = select("#region").hidden = name === "login"
  document.querySelectorAll("main > section").forEach(section => section.hidden = section.id !== name)
  document.querySelectorAll("nav button").forEach(button => {
    if (button.dataset.page === current) button.setAttribute("aria-current", "page")
    else button.removeAttribute("aria-current")
  })
  if (name === "jobs") refreshTasks()
  if (name === "profile") renderProfile()
  if (name === "subscriptions") loadSubscriptions()
  if (name === "dashboard") loadDashboard()
  updateBack()
  window.scrollTo(0, 0)
  if (name === "discover" && !results.childElementCount) return browse()
}

function highlight() {
  results.querySelectorAll(".result").forEach((button, index) => {
    const card = cards[index]
    const active = card.kind === activeCard?.kind && card.id === activeCard.id && card.storefront === activeCard.storefront
    button.classList.toggle("active", active)
    button.querySelector("use").setAttribute("href", active ? "#bars" : "#chevron")
  })
}

const subscriptionPath = card => `subscriptions/${encodeURIComponent(card.id)}?storefront=${encodeURIComponent(card.storefront)}`

function artistActions() {
  const known = typeof artist.subscribed === "boolean"
  const busy = updatingArtists.has(subscriptionPath(artist))
  const label = busy ? "正在更新…" : !known ? "重查订阅" : artist.subscribed ? "取消订阅" : "订阅新发行"
  return `<div class="artist-actions wide">
    <button class="return" data-action="artist-back">${icon("chevron")}返回${fromSubscriptions ? "订阅" : "搜索"}</button>
    <button class="secondary" data-action="subscribe" ${busy ? "disabled" : ""}>${icon("bell")}${label}</button>
    <small>${escapeText(artist.storefront.toUpperCase())} 区 · 新发行通过 Bot 私聊提醒，不会自动下载。</small></div>`
}

function renderCards(more) {
  select("#count").textContent = `${cards.length}${more ? "+" : ""} ${artist || kind === "saved" || kind === "album" ? "张" : kind === "song" ? "首" : "位"}`
  results.className = artist ? "album" : kind
  results.innerHTML = (artist ? artistActions() : "") +
    (cards.map((card, index) => `<button class="result" data-index="${index}">${cover(card, card.kind === "album" ? "results" : "small")}
      ${info(card.name, [card.artist, card.date?.slice(0, 4), card.count && `${card.count} 首`].filter(Boolean).join(" · "))}
      ${icon("chevron")}</button>`).join("") || empty(kind === "saved" ? "点专辑旁的爱心，收藏喜欢的专辑。" : "没有匹配结果，试试其他关键词。")) +
    (more ? `<button class="secondary wide" data-action="more">加载更多</button>` : "")
  highlight()
}

async function browse(append = false, enter = false) {
  clearTimeout(searchTimer)
  const version = ++catalogVersion
  const text = query.value.trim()
  const link = /^https?:\/\//i.test(text) && kind !== "saved" && !artist
  const heading = {album: "专辑榜", song: "歌曲榜", artist: "艺人", saved: "收藏的专辑"}
  select("#results-title").textContent = artist ? `${artist.name || "艺人"}的专辑` :
    link ? "链接识别" : text && kind !== "saved" ? "搜索结果" : heading[kind]
  select("[data-action=clear]").hidden = !query.value
  select("kbd").hidden = !!query.value
  document.querySelectorAll("[data-kind]").forEach(button => button.setAttribute("aria-pressed", button.dataset.kind === kind))
  updateBack()
  if (!append) {
    cards = []
    detailVersion++
    activeCard = album = null
    detail.hidden = true
    select("#count").textContent = ""
    results.innerHTML = empty("正在读取音乐目录…")
  }
  if (!artist && kind === "artist" && !text) {
    results.innerHTML = empty("输入艺人名字，查看发行的专辑。")
    return
  }
  try {
    if (link) {
      const target = await api("resolve", "POST", {url: text})
      if (version !== catalogVersion) return
      if (target.kind === "artist") return openCard(target)
      cards = [target]
      return openCard(target, true, true)
    }
    const params = new URLSearchParams({storefront: artist?.storefront || account.storefront, offset: cards.length})
    if (!artist && kind !== "saved") {
      params.set("q", text)
      params.set("kind", kind)
    }
    const path = artist ? `artists/${encodeURIComponent(artist.id)}/albums` : kind === "saved" ? "favorites" : "search"
    const [data, state] = await Promise.all([
      api(`${path}?${params}`),
      artist && !append ? api(subscriptionPath(artist)).catch(() => null) : null
    ])
    if (version !== catalogVersion) return
    if (state) artist.subscribed = state.subscribed
    cards.push(...data.items)
    renderCards(data.more)
    if (!append && cards.length && (enter || (!compact.matches && cards[0].kind !== "artist"))) {
      await openCard(cards[0], enter)
    }
  } catch (error) {
    if (version === catalogVersion) results.innerHTML = empty(error.message, "reload")
  }
}

async function openCard(card, explicit = true, resolved = false) {
  if (card.kind === "artist") {
    fromSubscriptions = page === "subscriptions"
    artist = {...card}
    if (fromSubscriptions) {
      kind = "artist"
      query.value = artist.name
      results.replaceChildren()
      return showPage("discover")
    }
    return browse()
  }
  const version = ++detailVersion
  activeCard = card
  album = null
  detail.hidden = false
  detail.innerHTML = mobileBar + empty("正在加载曲目…")
  if (explicit && compact.matches && page === "discover" && !document.body.classList.contains("expanded")) {
    previousScroll = window.scrollY
    document.body.classList.add("expanded")
    query.blur()
    window.scrollTo(0, 0)
    updateBack()
  }
  highlight()
  try {
    const data = await api(`${card.kind}s/${encodeURIComponent(card.id)}?storefront=${encodeURIComponent(card.storefront)}`)
    if (version !== detailVersion) return
    album = data
    if (resolved) {
      cards = [activeCard = album]
      renderCards(false)
    }
    const key = `${album.storefront}:${album.id}:${album.revision}`
    if (album.selected || !selections.has(key)) {
      const track = album.tracks.find(item => item.id === album.selected && item.available)
      selections.set(key, new Set(track ? [track.id] : []))
    }
    selected = selections.get(key)
    renderAlbum()
    if (document.body.classList.contains("expanded")) {
      select("#detail h1").focus({preventScroll: true})
    }
  } catch (error) {
    if (version !== detailVersion) return
    detail.innerHTML = mobileBar + empty(error.message, "reload-detail")
    if (resolved) results.innerHTML = empty(error.message, "reload")
  }
}

function duration(milliseconds) {
  const seconds = Math.round(milliseconds / 1000)
  return seconds ? `${Math.floor(seconds / 60)}:${String(seconds % 60).padStart(2, "0")}` : "—"
}

function renderAlbum() {
  const {tracks, saved} = album
  const minutes = Math.round(tracks.reduce((sum, track) => sum + track.duration, 0) / 60000)
  const discs = tracks.some(track => track.disc > 1)
  const numbers = new Map()
  function trackNumber(track) {
    const disc = track.disc || 1
    const number = track.number || (numbers.get(disc) || 0) + 1
    numbers.set(disc, number)
    return discs ? `${disc}·${number}` : number
  }
  const region = album.storefront.toUpperCase()
  const subtitle = [album.date?.slice(0, 4), `${tracks.length} 首`, minutes && `${minutes} 分钟`, region].filter(Boolean).join(" · ")
  detail.innerHTML = `${mobileBar}
    <button class="round save" data-action="save" aria-label="收藏专辑" aria-pressed="${saved}">${icon("heart")}</button>
    <div class="hero">${cover(album)}<div class="metadata"><div class="category">${icon("disc")}专辑</div>
      <h1 tabindex="-1">${escapeText(album.name)}</h1>
      <button class="artist-link" data-action="artist">${escapeText(album.artist)}${icon("chevron")}</button>
      <p>${escapeText(subtitle)}</p><a class="official" target="_blank" rel="noopener noreferrer" href="https://music.apple.com/${escapeText(album.storefront)}/album/${escapeText(album.id)}${album.selected ? `?i=${escapeText(album.selected)}` : ""}">在 Apple Music 打开 ↗</a></div></div>
    <div class="track-head"><h2>曲目</h2><span id="picked" aria-live="polite"></span><button data-action="all"></button></div>
    <div class="tracks${discs ? " multi" : ""}">${tracks.map(track => `<label>
      <span class="order">${trackNumber(track)}</span>
      <span class="song-name">${escapeText(track.name)}${track.artist && track.artist !== album.artist ? `<small>${escapeText(track.artist)}</small>` : ""}</span>
      <span class="duration">${track.available ? duration(track.duration) : "不可用"}</span>
      ${track.available ? `<input type="checkbox" value="${escapeText(track.id)}" ${selected.has(track.id) ? "checked" : ""}><span class="box">${icon("check")}</span>` : ""}</label>`).join("")}</div>
    <div class="actions"><button class="settings" data-action="options">${icon("options")}${settingsText(account.preferences)}${icon("chevron")}</button>
      <button class="primary" data-action="next"></button></div>`
  updateSelection()
}

function updateSelection() {
  const total = album.tracks.filter(track => track.available).length
  select("#picked").textContent = `已选 ${selected.size} / ${total}`
  select("[data-action=all]").textContent = total && selected.size === total ? "取消全选" : "全选"
  select("[data-action=all]").disabled = !total
  const next = select("[data-action=next]")
  next.disabled = !selected.size
  next.innerHTML = `下一步 · ${selected.size} 首 ${icon("arrow")}`
}

function openOptions(submit) {
  const options = account.preferences
  const choices = (name, title, values) => `<fieldset><legend>${title}</legend><div class="choice-group">
    ${Object.entries(values).map(([value, label]) => `<label><input type="radio" name="${name}" value="${value}" ${options[name] === value ? "checked" : ""}><span>${label}</span></label>`).join("")}</div></fieldset>`
  const toggle = (name, label) => `<label class="toggle">${label}<input type="checkbox" name="${name}" ${options[name] ? "checked" : ""}></label>`
  modal.innerHTML = `<div class="dialog-head"><h2 id="modal-title">${submit ? "确认任务" : "默认设置"}</h2>
    <button class="round" data-action="close" aria-label="关闭">${icon("close")}</button></div>
    ${submit ? `<div class="summary">${cover(album, "small")}${info(album.name, `${album.artist} · 已选 ${selected.size} 首`)}</div>` : ""}
    ${choices("format", "音频格式", {aac: "AAC", alac: "ALAC", flac: "FLAC"})}
    ${choices("delivery", "发送方式", {individual: "逐首发送", zip: "ZIP 打包"})}
    ${toggle("embedLyrics", "内嵌歌词")}${toggle("embedCover", "内嵌封面")}
    <p class="hint">${submit ? `将发送至你的 Bot 私聊。${account.limited ? "本次占用 1 次额度。" : ""}仅调整本次任务。` : "保存后应用于之后创建的 Mini App 任务。"}</p>
    <p class="warning" role="alert"></p>
    <button class="primary full" data-action="${submit ? "submit" : "preferences"}">${submit ? `创建任务 ${icon("plane")}` : "保存设置"}</button>`
  modal.showModal()
  updateBack()
}

async function submitOptions(submit) {
  const options = {
    format: select("[name=format]:checked").value,
    delivery: select("[name=delivery]:checked").value,
    embedLyrics: select("[name=embedLyrics]").checked,
    embedCover: select("[name=embedCover]").checked
  }
  if (submit) {
    const {kind, id, storefront, revision} = album
    const trackIds = album.tracks.filter(track => selected.has(track.id)).map(track => track.id)
    await createTask("tasks", {source: {kind, id, storefront, revision}, trackIds, options})
  } else {
    account.preferences = await api("me/preferences", "PATCH", options)
    if (album) renderAlbum()
    if (page === "profile") renderProfile()
    notify("默认设置已保存")
  }
  modal.close()
}

async function createTask(path, body) {
  const signature = path + JSON.stringify(body)
  if (!pending.has(signature)) pending.set(signature, crypto.randomUUID())
  const task = await api(path, "POST", body, pending.get(signature))
  pending.delete(signature)
  linkedTask = task.id
  taskSource = "all"
  tasks.unshift(task)
  showPage("jobs")
  notify("任务已提交")
}

const statusText = {
  queued: "排队中", running: "处理中", prepared: "已准备", delivering: "发送中",
  cancel_requested: "正在取消", succeeded: "已送达", partial: "部分失败",
  failed: "失败", cancelled: "已取消", needs_confirmation: "待确认"
}
const active = task => ["queued", "running", "delivering", "cancel_requested"].includes(task.status)

function taskCard(task) {
  const time = new Date(task.created).toLocaleString("zh-CN", {month: "numeric", day: "numeric", hour: "2-digit", minute: "2-digit"})
  if (task.origin === "bot") {
    const media = {song: "歌曲", album: "专辑", artist: "艺人", "music-video": "音乐视频", playlist: "歌单", station: "电台"}
    const label = `${media[task.mediaType] || "媒体"}${task.mediaId ? ` · ${task.mediaId}` : ""}`
    const elapsed = task.durationMs > 0 ? `<span>耗时 ${Math.ceil(task.durationMs / 1000)} 秒</span>` : ""
    return `<article class="panel job ${task.status === "succeeded" ? "complete" : "partial"}">
      <div class="summary"><span class="bot-icon">${icon("plane")}</span>
      <span class="info"><strong>${escapeText(label)}</strong><small class="bot-time"><span>Bot 私聊 · ${escapeText(time)}</span>${elapsed}</small></span>
      <span class="status">${task.status === "succeeded" ? "已完成" : statusText[task.status]}</span></div></article>`
  }
  const sent = task.items.filter(item => item.status === "succeeded").length
  const failed = task.items.filter(item => item.status === "failed").length
  const state = active(task) ? "running" : task.status === "succeeded" ? "complete" : "partial"
  const retry = failed && ["partial", "failed", "needs_confirmation"].includes(task.status)
  return `<article class="panel job ${state}" data-task="${escapeText(task.id)}">
    <div class="summary">${cover(task.album, "small")}${info(task.album.name, task.album.artist)}<span class="status">${statusText[task.status]}</span></div>
    <p class="job-options">Mini App · ${time} · ${escapeText(settingsText(task.options))}${task.parent ? " · 失败重试" : ""}</p>
    <progress aria-label="已送达" value="${sent}" max="${task.items.length}"></progress>
    <div class="job-actions"><span>已送达 ${sent} / ${task.items.length} 首${failed ? ` · ${failed} 首失败` : ""}</span>
      ${active(task) && task.status !== "cancel_requested" ? `<button class="secondary" data-action="cancel">取消任务</button>` : ""}
      ${retry ? `<button class="secondary" data-action="retry">仅重试失败的 ${failed} 首</button>` : ""}</div>
    ${task.status === "needs_confirmation" ? `<p class="warning">请先检查 Bot 私聊，待确认曲目不会自动重发。</p>` : ""}
    <details><summary>查看曲目</summary>${task.items.map(item => `<div class="item">${info(item.name, item.reason)}<small>${statusText[item.status]}</small></div>`).join("")}</details>
  </article>`
}

function renderTasks(error = "", loading = false) {
  const focus = document.activeElement
  const focusedTask = focus.closest("[data-task]")?.dataset.task
  const focusTarget = focus.matches("summary") ? "summary" : "button"
  const opened = new Set([...jobs.querySelectorAll("details[open]")].map(node => node.parentElement.dataset.task))
  if (linkedTask) opened.add(linkedTask)
  const ordered = [...tasks].sort((left, right) => Number(active(right)) - Number(active(left)))
  const sources = {all: "全部", mini: "Mini App", bot: "Bot 私聊"}
  const hint = !account.botHistoryEnabled ? "Bot 历史已关闭，仅显示 Mini App 任务。" :
    taskSource === "mini" ? "关闭页面后任务会继续处理。" : "Bot 私聊仅列出已结束的任务，按结束时间排序。"
  jobs.innerHTML = `<h1>任务</h1><p>${hint}</p>
    ${account.botHistoryEnabled ? `<div class="tabs" role="group" aria-label="任务来源">${Object.entries(sources).map(([source, label]) =>
      `<button data-action="source" data-source="${source}" aria-pressed="${source === taskSource}">${label}</button>`).join("")}</div>` : ""}
    ${error ? empty(error, "refresh") : ""}
    ${loading ? empty("正在读取任务…") : ordered.map(taskCard).join("") || (error ? "" : taskSource === "bot" ? empty("暂无 Bot 私聊历史。") : empty("还没有任务。", "discover", "去找音乐"))}
    ${hasMoreTasks ? `<button class="secondary full" data-action="more-tasks">加载更多</button>` : ""}`
  jobs.querySelectorAll("[data-task]").forEach(node => {
    const button = node.querySelector("button")
    if (button) button.disabled = busyTasks.has(node.dataset.task)
    node.querySelector("details").open = opened.has(node.dataset.task)
    if (node.dataset.task === focusedTask) (node.querySelector(focusTarget) || node.querySelector("summary")).focus({preventScroll: true})
    if (node.dataset.task === linkedTask) node.scrollIntoView({block: "nearest"})
  })
  if (focus.dataset.action === "more-tasks") jobs.querySelector("[data-action=more-tasks]")?.focus({preventScroll: true})
  if (focus.dataset.source) jobs.querySelector(`[data-source="${taskSource}"]`)?.focus({preventScroll: true})
  linkedTask = null
}

async function refreshTasks(append = false, poll = false) {
  clearTimeout(pollTimer)
  if (!token || document.hidden) return
  const version = ++taskVersion
  if (page === "jobs" && !jobs.childElementCount) jobs.innerHTML = empty("正在读取任务…")
  try {
    if (poll) {
      const running = tasks.filter(active)
      const updates = new Map()
      for (let offset = 0; offset < running.length; offset += 100) {
        const params = new URLSearchParams(running.slice(offset, offset + 100).map(task => ["id", task.id]))
        const batch = await api(`tasks?${params}`)
        if (version !== taskVersion) return
        batch.forEach(task => updates.set(task.id, task))
      }
      tasks = tasks.map(task => updates.get(task.id) || task)
    } else {
      const offset = append ? taskOffset : 0
      const data = await api(`tasks?source=${taskSource}&offset=${offset}`)
      if (version !== taskVersion) return
      taskOffset = offset + data.items.length
      tasks = append ? [...new Map([...tasks, ...data.items].map(task => [task.id, task])).values()] : data.items
      hasMoreTasks = data.more
      if (linkedTask && !tasks.some(task => task.id === linkedTask)) {
        const target = await api(`tasks/${encodeURIComponent(linkedTask)}`)
        if (version !== taskVersion) return
        tasks.unshift(target)
      }
    }
    select("#active-dot").hidden = !tasks.some(active)
    if (page === "jobs") renderTasks()
  } catch (error) {
    if (version !== taskVersion) return
    if (page === "jobs") {
      linkedTask = null
      renderTasks(error.message)
    }
  } finally {
    if (token && version === taskVersion && tasks.some(active) && !document.hidden) {
      pollTimer = setTimeout(() => refreshTasks(false, true), page === "jobs" ? 4000 : 15000)
    }
  }
}

const returnProfile = `<button class="return" data-action="back">${icon("chevron")}我的</button>`

async function loadSubscriptions(append = false) {
  const version = ++pageVersion
  const section = select("#subscriptions")
  const heading = `${returnProfile}<h1>艺人订阅</h1><p>新发行通过 Bot 私聊提醒。只推送链接，不消耗发送额度。</p>`
  if (!append) section.innerHTML = heading + empty("正在读取订阅…")
  try {
    const offset = append ? subscriptions.length : 0
    const data = await api(`subscriptions?offset=${offset}`)
    if (version !== pageVersion) return
    subscriptions = append ? subscriptions.concat(data.items) : data.items
    section.innerHTML = heading + (subscriptions.length ? `<div class="panel artist">${subscriptions.map((card, index) =>
      `<div class="sub-row"><button class="result" data-action="sub-open" data-sub="${index}">
        ${cover(card, "small")}${info(card.name, `${card.storefront.toUpperCase()} 区`)}${icon("chevron")}</button>
        <button class="secondary" data-action="unsubscribe" data-sub="${index}" aria-label="取消订阅 ${escapeText(card.name)}">取消订阅</button></div>`).join("")}</div>` :
      empty("还没有订阅艺人。", "find-artist", "去搜索艺人")) +
      (data.more ? `<button class="secondary full" data-action="more-subscriptions">加载更多</button>` : "")
    if (append) section.querySelector(`[data-sub="${offset}"]`)?.focus()
  } catch (error) {
    if (version === pageVersion) section.innerHTML = heading + empty(error.message, "subscriptions")
  }
}

async function changeSubscription(card, remove = false) {
  const path = subscriptionPath(card)
  if (updatingArtists.has(path)) return
  const method = remove || card.subscribed ? "DELETE" : card.subscribed === false ? "PUT" : "GET"
  updatingArtists.add(path)
  if (card === artist && select(".artist-actions")) select(".artist-actions").outerHTML = artistActions()
  try {
    const state = await api(path, method)
    if (artist && subscriptionPath(artist) === path) artist.subscribed = state.subscribed
    if (method !== "GET") {
      notify(state.subscribed ? "已订阅新发行" : "已取消订阅")
      if (page === "subscriptions") await loadSubscriptions()
    }
  } finally {
    updatingArtists.delete(path)
    if (artist && subscriptionPath(artist) === path && select(".artist-actions")) {
      select(".artist-actions").outerHTML = artistActions()
      if (page === "discover" && document.activeElement === document.body) select("[data-action=subscribe]").focus({preventScroll: true})
    }
  }
}

function dashboardContent(data) {
  const sources = data.botHistoryEnabled ? ["mini", "bot"] : ["mini"]
  const peak = Math.max(1, ...data.days.flatMap(day => sources.map(source => day[source])))
  const labels = {mini: "Mini App", bot: "Bot"}
  const metrics = [["排队中", data.queued], ["工作线程占用", `${data.active} / ${data.workers}`],
    ["登记用户", data.miniUsers], ["订阅用户", data.subscribers], ["订阅总数", data.subscriptions], ["艺人和地区组合", data.artists]]
  return `<div class="section-label"><h1>管理看板</h1><button class="secondary" data-action="dashboard">刷新</button></div>
    <p>更新于 ${escapeText(new Date(data.asOf).toLocaleString("zh-CN"))} · 本地时间</p>
    <div class="panel metrics">${metrics.map(([name, value]) => `<div><small>${name}</small><strong>${value}</strong></div>`).join("")}</div>
    <div class="panel trend"><h2>近 7 天任务量 <small>UTC</small></h2>
      <div class="legend">${sources.map(source => `<span class="${source}">${labels[source]} ${data.days.reduce((total, day) => total + day[source], 0)}</span>`).join("")}</div>
      ${data.days.map(day => `<div class="day"><small>${escapeText(day.date.slice(5).replace("-", "/"))}</small><div>
        ${sources.map(source => `<div class="series ${source}"><progress aria-label="${escapeText(day.date)} ${labels[source]}" value="${day[source]}" max="${peak}"></progress><span>${day[source]}</span></div>`).join("")}
      </div></div>`).join("")}
      <p class="hint">Mini App 按创建时间统计。${data.botHistoryEnabled ? "Bot 按完成时间统计，含群聊，仅计入仍保留的历史。" : "Bot 历史已关闭。"}</p>
    </div><div class="panel breakdown"><h2>近 7 天任务状态</h2>${sources.map(source =>
      `<div><strong>${labels[source]}</strong><p>${Object.entries(data[source + "Status"]).map(([status, count]) =>
        `${status === "succeeded" ? "已完成" : statusText[status] || "其他"} ${count}`).join(" · ") || "暂无记录"}</p></div>`).join("")}</div>`
}

async function loadDashboard() {
  const section = select("#dashboard")
  const version = ++pageVersion
  section.innerHTML = returnProfile + empty("正在读取统计…")
  try {
    const data = await api("admin/dashboard")
    if (version === pageVersion) section.innerHTML = returnProfile + dashboardContent(data)
  } catch (error) {
    if (version === pageVersion) section.innerHTML = returnProfile + empty(error.message, "dashboard")
  }
}

function quotaText() {
  if (!account.limited) return "当前账号不限次数。"
  let text = `当前可用 ${account.available} 次。`
  if (account.dailyQuota) text += `过去 24 小时已用 ${account.dailyUsed} / ${account.dailyQuota} 次。`
  if (!account.available) {
    const wait = Math.max(account.nextIn, account.dailyQuota && account.dailyUsed >= account.dailyQuota ? account.dailyResetIn : 0)
    if (wait > 0) {
      const minutes = Math.ceil(wait / 60)
      const hours = Math.floor(minutes / 60)
      const duration = [hours && `${hours} 小时`, minutes % 60 && `${minutes % 60} 分钟`].filter(Boolean).join(" ")
      text += `约 ${wait < 60 ? `${wait} 秒` : duration}后可再次使用。`
    }
  }
  return text
}

async function renderProfile() {
  const profile = select("#profile")
  const version = ++pageVersion
  try {
    const data = await api("me")
    if (version !== pageVersion) return
    account = data
    profile.innerHTML = `<h1>我的</h1><p>音乐目录 · ${escapeText(account.storefront.toUpperCase())}</p>
      <div class="panel profile-list">
        <button data-action="favorites">${icon("heart")}收藏的专辑<small>查看全部</small>${icon("chevron")}</button>
        <button data-page="subscriptions">${icon("bell")}艺人订阅<small>新发行提醒</small>${icon("chevron")}</button>
        <button data-action="options">${icon("options")}默认设置<small>${escapeText(settingsText(account.preferences))}</small>${icon("chevron")}</button>
        <button data-page="jobs">${icon("list")}任务记录<small>查看进度</small>${icon("chevron")}</button>
        ${account.admin ? `<button data-page="dashboard">${icon("bars")}管理看板<small>近 7 天</small>${icon("chevron")}</button>` : ""}
      </div><div class="guide"><div class="section-label"><h2>发送额度</h2><button class="secondary" data-action="profile">刷新</button></div>
      <p>${quotaText()}</p>
      <p>Bot 与 Mini App 共用额度。</p></div>`
  } catch (error) {
    if (version === pageVersion) profile.innerHTML = empty(error.message, "profile")
  }
}

async function handle(button) {
  const {action, page: destination, kind: tab, index} = button.dataset
  if (destination) return showPage(destination)
  if (index !== undefined) return openCard(cards[index])
  if (tab || action === "favorites" || action === "artist") {
    kind = tab || (action === "artist" ? "artist" : "saved")
    artist = null
    if (kind === "saved") query.value = ""
    if (action === "artist") query.value = album.artist
    if (action) {
      results.replaceChildren()
      return showPage("discover")
    }
    return browse()
  }
  const taskId = button.closest("[data-task]")?.dataset.task
  switch (action) {
    case "theme": return setTheme(document.documentElement.dataset.theme !== "dark")
    case "back": return goBack()
    case "close": return modal.close()
    case "clear":
      query.value = ""
      artist = null
      query.focus()
      return browse()
    case "artist-back": return leaveArtist()
    case "subscribe": return artist && changeSubscription(artist)
    case "unsubscribe": return changeSubscription(subscriptions[button.dataset.sub], true)
    case "sub-open": return openCard(subscriptions[button.dataset.sub])
    case "subscriptions": return loadSubscriptions()
    case "more-subscriptions": return loadSubscriptions(true)
    case "find-artist":
      kind = "artist"
      artist = null
      query.value = ""
      results.replaceChildren()
      showPage("discover")
      return query.focus()
    case "dashboard": return loadDashboard()
    case "reload": return browse()
    case "reload-detail": return openCard(activeCard, true, !activeCard.name)
    case "more": return browse(true)
    case "save": {
      const target = album
      const result = await api(`favorites/${target.id}?storefront=${target.storefront}`, target.saved ? "DELETE" : "PUT")
      target.saved = result.saved
      if (target === album) button.setAttribute("aria-pressed", result.saved)
      if (kind === "saved" && !result.saved) {
        cards = cards.filter(card => card.id !== target.id || card.storefront !== target.storefront)
        renderCards(!!select("[data-action=more]"))
      }
      notify(result.saved ? "已收藏专辑" : "已取消收藏")
      break
    }
    case "all": {
      const boxes = [...detail.querySelectorAll("input")]
      const checked = selected.size !== boxes.length
      selected.clear()
      boxes.forEach(box => {
        box.checked = checked
        if (checked) selected.add(box.value)
      })
      return updateSelection()
    }
    case "next": return openOptions(true)
    case "options": return openOptions(false)
    case "submit": return submitOptions(true)
    case "preferences": return submitOptions(false)
    case "cancel": {
      const cancelled = await api(`tasks/${taskId}/cancel`, "POST")
      tasks = tasks.map(task => task.id === taskId ? cancelled : task)
      return refreshTasks(false, true)
    }
    case "retry": return createTask(`tasks/${taskId}/retry-failed`, {})
    case "source":
      taskSource = button.dataset.source
      linkedTask = null
      tasks = []
      hasMoreTasks = false
      taskOffset = 0
      renderTasks("", true)
      return refreshTasks()
    case "more-tasks": return refreshTasks(true)
    case "refresh": return refreshTasks()
    case "profile": return renderProfile()
    case "discover": return showPage("discover")
  }
}

document.addEventListener("click", async event => {
  const button = event.target.closest("button")
  if (!button || button.disabled) return
  const lock = ["save", "submit", "preferences", "cancel", "retry", "more", "more-tasks", "unsubscribe", "more-subscriptions", "profile"].includes(button.dataset.action)
  const taskId = button.closest("[data-task]")?.dataset.task
  if (lock) button.disabled = true
  if (taskId) busyTasks.add(taskId)
  try {
    await handle(button)
  } catch (error) {
    if (modal.open) select("dialog .warning").textContent = error.message
    else notify(error.message)
  } finally {
    if (lock) button.disabled = false
    if (taskId) {
      busyTasks.delete(taskId)
      const current = jobs.querySelector(`[data-task="${CSS.escape(taskId)}"] button`)
      if (current) current.disabled = false
    }
  }
})
detail.addEventListener("change", event => {
  const box = event.target
  if (box.checked) selected.add(box.value)
  else selected.delete(box.value)
  updateSelection()
})
query.addEventListener("input", event => {
  clearTimeout(searchTimer)
  catalogVersion++
  detailVersion++
  artist = null
  if (kind === "saved") kind = "album"
  if (!event.isComposing) searchTimer = setTimeout(browse, 400)
})
document.addEventListener("keydown", event => {
  if (modal.open || !token || event.isComposing) return
  if (event.key === "Escape") goBack()
  if (event.key === "Enter" && event.target === query) browse(false, true)
  if (event.key === "/" && event.target !== query && page === "discover") {
    event.preventDefault()
    goBack()
    query.focus()
  }
})
modal.addEventListener("close", updateBack)
compact.addEventListener("change", () => {
  document.body.classList.remove("expanded")
  updateBack()
  if (!compact.matches && !album && cards.length && cards[0].kind !== "artist") openCard(cards[0], false)
})
document.addEventListener("visibilitychange", () => {
  if (document.hidden) clearTimeout(pollTimer)
  else if (token) refreshTasks()
})

async function start() {
  setTheme(telegram ? telegram.colorScheme === "dark" : matchMedia("(prefers-color-scheme: dark)").matches)
  telegram?.ready()
  if (!telegram?.initData) return loggedOut("请在 Bot 私聊发送 /start，点击「打开声屿」。")
  telegram.expand()
  telegram.onEvent("themeChanged", () => setTheme(telegram.colorScheme === "dark"))
  telegram.BackButton?.onClick(goBack)
  try {
    token = (await api("session", "POST", {initData: telegram.initData})).token
    account = await api("me")
    select("#region").textContent = account.storefront.toUpperCase()
    showPage(linkedTask ? "jobs" : "discover")
    if (!linkedTask) refreshTasks()
  } catch (error) {
    loggedOut(error.message)
  }
}

start()
