import { Playback } from './playback.js'

const byId = id => document.getElementById(id)
const files = byId('files')
const tags = byId('tags')
const table = byId('tracks')
const tbody = table.tBodies[0]
const seek = byId('seek')
const time = byId('time')
const playback = new Playback()
const playlistStorageKey = 'bungled98.playlist.v1'
const musicPrefix = '../music/'

const metadata = new Map()
const tagLabels = {
  title: 'Title', artist: 'Artist', album: 'Album', tracknumber: 'Track', date: 'Date',
}

let tracks = readPlaylist()
let trackRows = []
let selection = tracks[0] ?? null
let highlightedRow = null
let currentRow = null
let displayedTrack = null
let addQueue = Promise.resolve()
let libraryError = ''
let previewingSeek = false
let reportingConfig

function isTrack(track) {
  return typeof track?.name === 'string' && typeof track.url === 'string' &&
    track.url.startsWith(musicPrefix) && track.tags && typeof track.tags === 'object' &&
    !Array.isArray(track.tags) && Object.values(track.tags).every(value => typeof value === 'string')
}

function readPlaylist() {
  try {
    const stored = JSON.parse(localStorage.getItem(playlistStorageKey))
    if (!Array.isArray(stored)) return []
    return stored.filter(isTrack)
  } catch {
    return []
  }
}

function updatePlaylist(nextTracks, nextSelection) {
  tracks = nextTracks
  selection = nextSelection
  try {
    localStorage.setItem(playlistStorageKey, JSON.stringify(tracks))
  } catch {
    // The playlist can still be edited when storage is blocked or full.
  }
  renderPlaylist()
}

function element(tag, text) {
  const node = document.createElement(tag)
  if (text !== undefined) node.textContent = text
  return node
}

function metadataFor(path) {
  if (!metadata.has(path)) {
    const request = (async () => {
      const response = await fetch(`../meta/${path}meta.json`)
      if (!response.ok) throw new Error(`HTTP ${response.status}`)
      const { folders, songs } = await response.json()
      return {
        folders,
        entries: songs.map(song => ({
          ...song,
          tags: song.tags ?? {},
          url: `${musicPrefix}${path}${encodeURIComponent(song.name)}`,
        })),
      }
    })()
    metadata.set(path, request)
    request.catch(() => metadata.delete(path))
  }
  return metadata.get(path)
}

const folderPath = (path, folder) => `${path}${encodeURIComponent(folder)}/`

async function folderTracks(path) {
  const { folders, entries } = await metadataFor(path)
  const children = await Promise.all(folders.map(folder => folderTracks(folderPath(path, folder))))
  return entries.concat(children.flat())
}

function isFileName(name) {
  return typeof name === 'string' && name.length > 0 && name !== '.' && name !== '..' &&
    !name.includes('/') && !name.includes('\\')
}

function trackPathParts(url) {
  if (!url.startsWith(musicPrefix) || /[?#]/.test(url)) return
  try {
    const parts = url.slice(musicPrefix.length).split('/').map(decodeURIComponent)
    if (parts.every(isFileName)) return parts
  } catch {
    return
  }
}

async function loadReportingConfig() {
  const response = await fetch('/config/player.json')
  if (!response.ok) return
  const { reporting } = await response.json()
  if (typeof reporting?.url !== 'string' || typeof reporting?.token !== 'string' || !reporting.token) return
  const url = new URL(reporting.url)
  if (['https:', 'http:'].includes(url.protocol) && !url.username && !url.password) {
    return { url, token: reporting.token }
  }
}

async function reportPlayback({ detail: { track, position, duration } }) {
  const parts = trackPathParts(track.url)
  if (!parts) return
  const config = await (reportingConfig ??= loadReportingConfig().catch(() => undefined))
  if (!config) return

  try {
    const response = await fetch(config.url, {
      method: 'POST',
      credentials: 'omit',
      redirect: 'error',
      keepalive: true,
      headers: { Authorization: `Bearer ${config.token}`, 'Content-Type': 'application/json' },
      body: JSON.stringify({
        path: parts.join('/'),
        position_ms: Math.round(position * 1000),
        duration_ms: Math.round(duration * 1000),
      }),
    })
    if (!response.ok) console.warn(`Playback report returned HTTP ${response.status}.`)
  } catch {
    console.warn('Could not send playback report.')
  }
}

function coverURL(track) {
  if (!Array.isArray(track.cover) || track.cover.length !== 2) return
  const [tree, coverPath] = track.cover
  if ((tree !== 'music' && tree !== 'meta') || typeof coverPath !== 'string') return
  const path = trackPathParts(track.url)
  if (!path) return
  path.pop()

  const parts = coverPath.split('/')
  if (!isFileName(parts.at(-1))) return
  // A shared cover can live one level above the track's disc folder.
  for (const part of parts) {
    if (isFileName(part)) path.push(part)
    else if (part === '..' && path.length) path.pop()
    else return
  }
  return `../${tree}/${path.map(encodeURIComponent).join('/')}`
}

async function playlistIndex(path) {
  const response = await fetch(`../playlists/${path}meta.json`)
  if (!path && response.status === 404) return { folders: [], entries: [] }
  if (!response.ok) throw new Error(`HTTP ${response.status}`)
  const index = await response.json()
  if (!Array.isArray(index?.folders) || !index.folders.every(isFileName) ||
      !Array.isArray(index.playlists) || !index.playlists.every(entry =>
        isFileName(entry?.file) && typeof entry.title === 'string' && entry.title.trim())) {
    throw new Error('Invalid playlist index')
  }
  return { folders: index.folders, entries: index.playlists }
}

async function playlistTracks(path, file) {
  const response = await fetch(`../playlists/${path}${encodeURIComponent(file)}`)
  if (!response.ok) throw new Error(`HTTP ${response.status}`)
  const playlist = await response.json()
  const notes = playlist?.notes ?? ''
  if (typeof notes !== 'string' || !Array.isArray(playlist?.tracks) ||
      !playlist.tracks.every(isTrack)) {
    throw new Error('Invalid playlist file')
  }
  return playlist.tracks.map(track => ({ ...track, playlistNotes: notes }))
}

function addTracks(load) {
  // Preserve the order of add actions even when a folder needs multiple requests.
  addQueue = addQueue.then(async () => {
    try {
      const additions = await load()
      // A file can appear more than once in the playlist.
      const nextTracks = tracks.concat(additions.map(track => ({ ...track })))
      libraryError = ''
      updatePlaylist(nextTracks, selection ?? nextTracks[0] ?? null)
    } catch (error) {
      libraryError = `Could not add tracks (${error.message}).`
      renderTransport()
    }
  })
}

function addButton(label, load) {
  const button = element('button', '+')
  button.type = 'button'
  button.className = 'tree-add'
  button.title = label
  button.setAttribute('aria-label', label)
  button.addEventListener('click', event => {
    if (event.detail <= 1) addTracks(load)
  })
  return button
}

const musicTree = {
  load: metadataFor,
  addFolder: folderTracks,
  entry(track) {
    const file = element('button', track.name)
    file.className = 'file'
    file.type = 'button'
    file.addEventListener('focus', () => renderTags(track))
    file.addEventListener('click', () => renderTags(track))
    return [file, addButton(`Add ${track.name}`, () => [track])]
  },
}

const playlistsTree = {
  load: playlistIndex,
  entry({ file, title }, path) {
    return [element('span', title), addButton(`Add playlist ${title}`, () => playlistTracks(path, file))]
  },
}

function treeFolder(tree, name, path = '', open = false) {
  const folder = element('div')
  folder.className = 'tree-folder'
  const details = element('details')
  const summary = element('summary', name)
  const list = element('ul')
  details.append(summary, list)
  folder.append(details)
  if (tree.addFolder) {
    folder.append(addButton(`Add all tracks in ${name}`, () => tree.addFolder(path)))
  }

  let loaded = false
  async function expand() {
    if (!details.open || loaded) return
    loaded = true
    list.replaceChildren(element('li', 'Loading…'))
    try {
      const { folders, entries } = await tree.load(path)
      const items = folders.map(folder => {
        const item = element('li')
        item.append(treeFolder(tree, folder, folderPath(path, folder)))
        return item
      })
      if (tree.addFolder && folders.length && entries.length) {
        const item = element('li', 'Files in this folder')
        item.className = 'tree-file'
        item.append(addButton('Add files in this folder', () => entries))
        items.unshift(item)
      }
      for (const entry of entries) {
        const item = element('li')
        item.className = 'tree-file'
        item.append(...tree.entry(entry, path))
        items.push(item)
      }
      if (!items.length && tree === playlistsTree) items.push(element('li', 'No saved playlists.'))
      list.replaceChildren(...items)
    } catch (error) {
      const item = element('li', `Could not load folder (${error.message}). `)
      const retry = element('button', 'Retry')
      retry.type = 'button'
      retry.addEventListener('click', () => {
        loaded = false
        expand()
      })
      item.append(retry)
      list.replaceChildren(item)
    }
  }

  details.addEventListener('toggle', expand)
  details.open = open
  return folder
}

function renderTags(track) {
  if (!track) {
    const hint = element('p', 'Select a track to see its tags.')
    hint.className = 'hint'
    tags.replaceChildren(hint)
    return
  }

  const list = element('dl')
  for (const [key, value] of Object.entries(track.tags)) {
    if (value) list.append(element('dt', tagLabels[key] ?? key), element('dd', value))
  }
  list.append(element('dt', 'File'), element('dd', track.name))
  if (typeof track.playlistNotes === 'string' && track.playlistNotes.trim()) {
    const notes = element('dd', track.playlistNotes)
    notes.className = 'playlist-notes'
    list.append(element('dt', 'Notes'), notes)
  }
  const artwork = coverURL(track)
  if (artwork) {
    const image = element('img')
    image.className = 'tag-cover'
    image.alt = track.tags.album ? `Cover art for ${track.tags.album}` : 'Cover art'
    image.decoding = 'async'
    image.addEventListener('error', () => image.remove(), { once: true })
    image.src = artwork
    const details = element('div')
    details.className = 'tag-details'
    details.append(list, image)
    tags.replaceChildren(details)
  } else {
    tags.replaceChildren(list)
  }
}

function markSelection(track) {
  selection = track
  highlightedRow?.removeAttribute('data-selected')
  highlightedRow = trackRows[tracks.indexOf(track)] ?? null
  highlightedRow?.setAttribute('data-selected', '')
  byId('remove').disabled = !track
  renderTags(track)
}

function sameAlbum(track, other) {
  const { artist, album } = track.tags
  return Boolean(artist && album && other &&
    artist === other.tags.artist && album === other.tags.album)
}

function albumHeader(text) {
  const row = element('tr')
  row.className = 'album-header'
  const cell = element('td')
  cell.colSpan = table.tHead.rows[0].cells.length - 1
  const label = element('div')
  label.className = 'album-label'
  label.append(element('span', text))
  cell.append(label)
  row.append(element('td'), cell)
  return row
}

function durationCell(track) {
  const format = millis => Number.isFinite(millis) && millis >= 0 ? timestamp(millis / 1000) : ''
  const cell = element('td', format(track.duration_ms))
  cell.className = 'track-duration'
  // Older playlists store track URLs and tags without the scanner's duration.
  if (track.duration_ms === undefined) {
    const parts = trackPathParts(track.url)
    if (parts) {
      const name = parts.pop()
      const folder = parts.reduce(folderPath, '')
      metadataFor(folder).then(({ entries }) => {
        cell.textContent = format(entries.find(entry => entry.name === name)?.duration_ms)
      }, () => {})
    }
  }
  return cell
}

function renderPlaylist() {
  const restoreFocus = tbody.contains(document.activeElement)
  trackRows = tracks.map((track, index) => {
    const row = element('tr')
    const title = element('button', track.tags.title || track.name)
    title.type = 'button'
    title.className = 'track-title'
    title.title = 'Double-click or press Enter to play'
    title.addEventListener('focus', () => markSelection(track))
    row.addEventListener('click', () => {
      title.focus()
      markSelection(track)
    })
    row.addEventListener('dblclick', () => playback.cue(track, true))
    const playlistNumber = element('td', index + 1)
    playlistNumber.className = 'track-number'
    const albumNumber = element('td', track.tags.tracknumber?.split('/')[0].trim() ?? '')
    albumNumber.className = 'track-number'
    const titleCell = element('td')
    titleCell.append(title)
    row.append(playlistNumber, albumNumber, titleCell, element('td', track.tags.artist || ''),
      element('td', track.tags.date || ''), element('td', track.tags.album || ''), durationCell(track))
    return row
  })
  const rows = []
  let wasInAlbum = false
  for (const [index, track] of tracks.entries()) {
    const matchesPrevious = sameAlbum(track, tracks[index - 1])
    const inAlbum = matchesPrevious || sameAlbum(track, tracks[index + 1])
    if (inAlbum && !matchesPrevious) {
      rows.push(albumHeader(`${track.tags.artist} — ${track.tags.album}`))
    } else if (!inAlbum && wasInAlbum) {
      rows.push(albumHeader('Uncategorized'))
    }
    rows.push(trackRows[index])
    wasInAlbum = inAlbum
  }
  tbody.replaceChildren(...rows)
  table.hidden = !tracks.length
  byId('playlist-empty').hidden = Boolean(tracks.length)
  byId('track-count').textContent = tracks.length ? `(${tracks.length})` : ''
  byId('clear').disabled = !tracks.length
  markSelection(selection)
  if (restoreFocus && highlightedRow) highlightedRow.querySelector('button').focus()
  playback.setTracks(tracks)
}

function removeSelected() {
  const index = tracks.indexOf(selection)
  if (index < 0) return
  const nextTracks = tracks.filter(track => track !== selection)
  updatePlaylist(nextTracks, nextTracks[Math.min(index, nextTracks.length - 1)] ?? null)
}

tbody.addEventListener('keydown', event => {
  const index = tracks.indexOf(selection)
  switch (event.key) {
    case 'Enter':
      event.preventDefault()
      if (selection) playback.cue(selection, true)
      break
    case 'Delete':
      event.preventDefault()
      removeSelected()
      break
    case 'ArrowDown':
    case 'ArrowUp': {
      event.preventDefault()
      const nextIndex = index + (event.key === 'ArrowDown' ? 1 : -1)
      trackRows[nextIndex]?.querySelector('button').focus()
      break
    }
  }
})

function timestamp(seconds) {
  const whole = Math.floor(seconds)
  return `${Math.floor(whole / 60)}:${String(whole % 60).padStart(2, '0')}`
}

function renderProgress() {
  const duration = playback.duration
  seek.disabled = duration === 0
  if (!previewingSeek) {
    seek.max = duration || 1
    seek.value = playback.position
  }
  const position = previewingSeek ? seek.valueAsNumber : playback.position
  seek.setAttribute('aria-valuetext', `${timestamp(position)} of ${timestamp(duration)}`)
  time.textContent = `${timestamp(position)} / ${timestamp(duration)}`
}

function renderTransport() {
  const { track, playing, error } = playback
  const index = tracks.indexOf(track)
  if (displayedTrack !== track) {
    displayedTrack = track
    previewingSeek = false
  }
  currentRow?.removeAttribute('aria-current')
  currentRow = trackRows[index] ?? null
  currentRow?.setAttribute('aria-current', 'true')

  const play = byId('play')
  play.textContent = playing ? '⏸︎' : '►'
  play.title = playing ? 'Pause' : 'Play'
  play.setAttribute('aria-label', play.title)
  play.disabled = !tracks.length
  byId('stop').disabled = !track
  byId('previous').disabled = index <= 0
  byId('next').disabled = index < 0 || index >= tracks.length - 1

  const title = track?.tags.title || track?.name
  const artist = track?.tags.artist
  const nowPlaying = byId('now-playing')
  const text = track ? [title, artist].filter(Boolean).join(' — ') : 'No track loaded'
  if (nowPlaying.textContent !== text) nowPlaying.textContent = text

  const status = byId('status')
  const message = error || libraryError || (playing && !playback.current ? 'Loading audio…' : '')
  if (status.textContent !== message) status.textContent = message
  status.hidden = !message
  renderProgress()
}

function playTrack() {
  if (playback.track) playback.play()
  else if (tracks.length) playback.cue(selection ?? tracks[0], true)
}

function adjacentTrack(step) {
  if (playback.track) return tracks[tracks.indexOf(playback.track) + step]
}

function moveTrack(step) {
  const track = adjacentTrack(step)
  if (track) playback.cue(track, playback.playing)
}

function setupAndroidAudioFocus() {
  const android = navigator.userAgentData?.platform === 'Android' ||
    /\bAndroid\b.*\bChrome\//.test(navigator.userAgent)
  if (!android) return

  // Chrome on Android needs a media element to request audio focus. The music
  // stays on Web Audio so track boundaries still use the same audio clock.
  const audio = new Audio()
  audio.loop = true
  audio.addEventListener('pause', () => {
    if (audio.paused && playback.playing) playback.pause()
  })

  playback.addEventListener('change', () => {
    if (playback.playing) {
      if (!audio.hasAttribute('src')) {
        audio.src = new URL('./media-session-silence.mp3', import.meta.url).href
      }
      if (audio.paused) {
        audio.play().catch(() => {
          // A rejected focus request should leave the music playing.
        })
      }
    } else {
      audio.pause()
      if (!playback.track && audio.hasAttribute('src')) {
        audio.removeAttribute('src')
        audio.load()
      }
    }
  })
}

function setupMediaSession() {
  const session = navigator.mediaSession
  if (!session) return

  function setAction(action, handler) {
    try {
      session.setActionHandler(action, handler)
    } catch (error) {
      if (error.name !== 'NotSupportedError' && !(error instanceof TypeError)) throw error
    }
  }

  setAction('play', playTrack)
  setAction('pause', () => playback.pause())
  setAction('stop', () => playback.stop())
  setAction('seekto', ({ seekTime }) => playback.seek(seekTime))
  setAction('seekbackward', ({ seekOffset }) => playback.seek(playback.position - (seekOffset ?? 10)))
  setAction('seekforward', ({ seekOffset }) => playback.seek(playback.position + (seekOffset ?? 10)))

  let publishedTrack = null
  playback.addEventListener('change', () => {
    const { track, duration, position } = playback
    if (track !== publishedTrack && typeof MediaMetadata === 'function') {
      publishedTrack = track
      const cover = track ? coverURL(track) : undefined
      session.metadata = track ? new MediaMetadata({
        title: track.tags.title || track.name,
        artist: track.tags.artist ?? '',
        album: track.tags.album ?? '',
        artwork: cover ? [{ src: cover }] : [],
      }) : null
    }

    session.playbackState = playback.current ? 'playing' : track ? 'paused' : 'none'
    session.setPositionState?.(duration > 0 ? { duration, position } : undefined)
    setAction('previoustrack', adjacentTrack(-1) ? () => moveTrack(-1) : null)
    setAction('nexttrack', adjacentTrack(1) ? () => moveTrack(1) : null)
  })
  setupAndroidAudioFocus()
}

byId('remove').addEventListener('click', removeSelected)
byId('clear').addEventListener('click', () => updatePlaylist([], null))
byId('play').addEventListener('click', () => {
  if (playback.playing) playback.pause()
  else playTrack()
})
byId('stop').addEventListener('click', () => playback.stop())
for (const [id, step] of [['previous', -1], ['next', 1]]) {
  byId(id).addEventListener('click', () => moveTrack(step))
}
byId('volume').addEventListener('input', event => playback.setVolume(event.target.valueAsNumber))
seek.addEventListener('input', () => {
  previewingSeek = true
  renderProgress()
})
seek.addEventListener('change', () => {
  if (!previewingSeek) return
  previewingSeek = false
  playback.seek(seek.valueAsNumber)
})
for (const event of ['blur', 'pointercancel']) {
  seek.addEventListener(event, () => {
    previewingSeek = false
    renderProgress()
  })
}

playback.addEventListener('change', renderTransport)
playback.addEventListener('playbackend', reportPlayback)
setupMediaSession()
if (tracks.length) renderPlaylist()
window.setInterval(renderProgress, 150)
files.append(treeFolder(playlistsTree, 'Playlists', '', true), treeFolder(musicTree, 'Music', '', true))
