// The audio clock owns track boundaries. The ended event only updates the
// transport state and opens a preload slot for the following track.
export class Playback extends EventTarget {
  tracks = []
  track = null
  playing = false
  error = ''
  offset = 0
  hasPlayback = false
  volume = 1
  buffers = new Map()
  request = 0

  notify() {
    this.dispatchEvent(new Event('change'))
  }

  get successor() {
    return this.tracks[this.tracks.indexOf(this.track) + 1]
  }

  get duration() {
    return this.buffers.get(this.track)?.buffer?.duration ?? 0
  }

  get position() {
    if (!this.current) return this.offset
    const elapsed = Math.max(0, this.context.currentTime - this.current.start)
    return Math.min(this.duration, this.offset + elapsed)
  }

  setTracks(tracks) {
    const index = this.tracks.indexOf(this.track)
    this.tracks = tracks
    if (this.track && !tracks.includes(this.track)) {
      this.cue(tracks[Math.min(index, tracks.length - 1)] ?? null, this.playing)
    } else {
      this.prepareNext()
      this.notify()
    }
  }

  cue(track, play = false) {
    this.reportEnd(this.position)
    this.halt()
    this.track = track
    this.offset = 0
    this.error = ''
    this.pruneBuffers()
    if (track && play) this.play()
    else this.notify()
  }

  load(track) {
    if (!this.buffers.has(track)) {
      const controller = new AbortController()
      const entry = { controller }
      entry.promise = (async () => {
        const response = await fetch(track.url, { signal: controller.signal })
        if (!response.ok) throw new Error(`HTTP ${response.status}`)
        const bytes = await response.arrayBuffer()
        controller.signal.throwIfAborted()
        entry.buffer = await this.context.decodeAudioData(bytes)
        return entry.buffer
      })()
      this.buffers.set(track, entry)
      // Drop failures so an explicit playback retry can fetch the file again.
      entry.promise.catch(() => {
        if (this.buffers.get(track) === entry) this.buffers.delete(track)
      })
    }
    return this.buffers.get(track).promise
  }

  pruneBuffers() {
    for (const [track, entry] of this.buffers) {
      if (track !== this.track && track !== this.successor) {
        entry.controller.abort()
        this.buffers.delete(track)
      }
    }
  }

  async play() {
    if (!this.track || this.playing) return
    const track = this.track
    const request = ++this.request
    this.playing = true
    this.error = ''
    this.notify()

    try {
      if (!this.context) {
        const AudioContext = window.AudioContext || window.webkitAudioContext
        this.context = new AudioContext()
        this.gain = this.context.createGain()
        this.gain.gain.value = this.volume
        this.gain.connect(this.context.destination)
      }

      const ready = Promise.all([this.context.resume(), this.load(track)])
      this.prepareNext()
      const [, buffer] = await ready
      if (request !== this.request) return

      if (this.offset >= buffer.duration) this.offset = 0
      this.current = this.schedule(track, buffer, this.context.currentTime + 0.02, this.offset)
      this.hasPlayback = true
      this.prepareNext()
      this.notify()
    } catch (error) {
      if (request !== this.request) return
      this.halt()
      this.error = `Could not play ${track.name} (${error.message}).`
      this.notify()
    }
  }

  schedule(track, buffer, start, offset = 0) {
    const node = this.context.createBufferSource()
    const slot = { track, node, start, end: start + (buffer.duration - offset) }
    node.buffer = buffer
    node.connect(this.gain)
    node.onended = () => {
      node.disconnect()
      if (this.current === slot) this.finish()
    }
    node.start(start, offset)
    return slot
  }

  prepareNext() {
    const track = this.successor
    if (this.next && this.next.track !== track) {
      this.cancel(this.next)
      this.next = null
    }
    this.pruneBuffers()
    if (!this.playing || !this.context || !track || this.next) return

    this.load(track).then(buffer => {
      if (this.buffers.get(track)?.buffer === buffer && track === this.successor &&
          !this.next && this.current &&
          this.current.end > this.context.currentTime) {
        this.next = this.schedule(track, buffer, this.current.end)
      }
    }).catch(() => {
      // Playback will retry the load and report any error if this track becomes current.
    })
  }

  finish() {
    this.reportEnd(this.duration)
    if (this.next) {
      this.current = this.next
      this.next = null
      this.track = this.current.track
      this.offset = 0
      this.hasPlayback = true
      this.prepareNext()
      this.notify()
    } else if (this.successor) {
      this.cue(this.successor, true)
    } else {
      this.current = null
      this.offset = this.duration
      this.playing = false
      this.notify()
    }
  }

  reportEnd(position) {
    if (!this.hasPlayback) return
    this.hasPlayback = false
    if (position >= 1) {
      this.dispatchEvent(new CustomEvent('playbackend', {
        detail: { track: this.track, position, duration: this.duration },
      }))
    }
  }

  cancel(slot) {
    if (!slot) return
    slot.node.onended = null
    slot.node.stop()
    slot.node.disconnect()
  }

  halt() {
    this.request++
    this.playing = false
    this.cancel(this.current)
    this.cancel(this.next)
    this.current = null
    this.next = null
  }

  pause() {
    this.offset = this.position
    this.halt()
    this.notify()
  }

  stop() {
    this.cue(this.track)
  }

  seek(position) {
    const buffer = this.buffers.get(this.track)?.buffer
    if (!buffer || !Number.isFinite(position)) return
    const resume = this.playing
    this.halt()
    this.offset = Math.max(0, Math.min(position, buffer.duration - 1 / buffer.sampleRate))
    if (resume) this.play()
    else this.notify()
  }

  setVolume(volume) {
    this.volume = volume
    if (this.gain) this.gain.gain.value = volume
  }
}
