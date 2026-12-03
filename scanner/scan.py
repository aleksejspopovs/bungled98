import argparse
import json
import re

from hashlib import sha256
from pathlib import Path
from tempfile import TemporaryDirectory
from time import time

import mutagen

def is_song(filename):
	return filename.lower().endswith(('.mp3', '.wav', '.flac', '.m4a'))

def natural_sort_key(s):
	s = s.lower()
	parts = re.split(r'([0-9]+)', s)
	parts = tuple(
		(0, int(part)) if part.isdigit() else (1, part)
		for part in parts
		if len(part) > 0
	)
	return parts

def flatten_tags(tags):
	match tags:
		case None:
			return None
		case [*parts]:
			return ' / '.join(parts)
		case tag if isinstance(tag, str):
			return tag
		case unknown:
			assert False, f"unexpected tag {unknown!r}"

def scan_song(path):
	file = mutagen.File(path, easy=True)

	return {
		k: v
		for k in ['artist', 'album', 'title', 'tracknumber', 'date']
		if (v := flatten_tags(file.get(k))) is not None
	}

def song_sorting_key(song_meta):
	return song_meta['name']

def read_index(path):
	try:
		with path.open() as index_file:
			index = json.load(index_file)
	except FileNotFoundError:
		return None
	except ValueError:
		return {}
	return index if isinstance(index, dict) else {}

def prune_output(input_root, output_root, live_folders, *, copied_playlists=False):
	if not output_root.is_dir():
		return

	def prune(folder):
		if folder == input_root and folder != output_root:
			return
		stale = folder not in live_folders

		for child in folder.iterdir():
			if not child.is_symlink() and child.is_dir():
				prune(child)
			elif stale and (
				child.name == 'meta.json' or (copied_playlists and child.suffix.lower() == '.json')
			):
				child.unlink()

		if stale and input_root != output_root and not any(folder.iterdir()):
			folder.rmdir()

	prune(output_root)

def scan_music(music_root, meta_root, *, last_updated, deep=False):
	music_root = music_root.resolve()
	meta_root = meta_root.resolve()
	live_folders = {meta_root}
	result = scan_music_folder(music_root, meta_root, meta_root, live_folders, last_updated, deep)
	if not meta_root.is_dir():
		meta_root.mkdir(parents=True, exist_ok=True)
	prune_output(music_root, meta_root, live_folders)
	return result

def scan_music_folder(music_root, meta_root, output_root, live_folders, last_updated, deep):
	assert music_root.is_dir()

	folders = []
	songs = []
	for child in music_root.iterdir():
		if child == output_root:
			continue
		if child.is_dir():
			folders.append(child.name)
		elif is_song(child.name):
			songs.append(child.name)

	folders.sort(key=lambda name: (natural_sort_key(name), name))

	total_songs = len(songs)
	nonempty_folders = []
	child_updated = False
	for folder in folders:
		folder_songs, updated = scan_music_folder(
			music_root / folder, meta_root / folder, output_root, live_folders, last_updated, deep,
		)
		child_updated |= updated
		if folder_songs:
			total_songs += folder_songs
			nonempty_folders.append(folder)

	if total_songs == 0 and meta_root != output_root:
		return 0, False

	live_folders.add(meta_root)
	meta_path = meta_root / 'meta.json'
	previous = read_index(meta_path)
	if previous is None:
		if total_songs == 0 and not child_updated:
			return 0, False
		previous = {}

	previous_songs = previous.get('songs', [])
	if deep or set(songs) != {song['name'] for song in previous_songs}:
		songs_with_meta = [
			{'name': name, 'tags': scan_song(music_root / name)}
			for name in songs
		]
		songs_with_meta.sort(key=song_sorting_key)
	else:
		songs_with_meta = previous_songs

	meta = {
		'folders': nonempty_folders,
		'songs': songs_with_meta,
		'total': total_songs,
	}
	if (
		not child_updated
		and isinstance(previous.get('last_updated'), str)
		and all(previous.get(key) == value for key, value in meta.items())
	):
		return total_songs, False

	meta['last_updated'] = last_updated
	meta_root.mkdir(parents=True, exist_ok=True)
	with meta_path.open('w') as meta_file:
		json.dump(meta, meta_file)
	return total_songs, True

def scan_playlist_file(path):
	content = path.read_bytes()
	try:
		playlist = json.loads(content)
	except ValueError as error:
		raise ValueError(f'{path}: invalid JSON ({error})') from error

	if not isinstance(playlist, dict) or not isinstance(playlist.get('tracks'), list):
		raise ValueError(f'{path}: expected a playlist object with a tracks array')
	if not isinstance(playlist.get('notes', ''), str):
		raise ValueError(f'{path}: notes must be a string')

	title = playlist.get('title', path.stem)
	if not isinstance(title, str) or not title.strip():
		raise ValueError(f'{path}: title must be a nonempty string')

	return {'file': path.name, 'title': title}, content

def write_playlist_file(path, content):
	path.parent.mkdir(parents=True, exist_ok=True)
	with TemporaryDirectory(dir=path.parent) as staging:
		pending = Path(staging) / path.name
		pending.write_bytes(content)
		pending.replace(path)

def scan_playlists(input_root, output_root, *, last_updated):
	input_root = input_root.resolve()
	output_root = output_root.resolve()
	copies = {}
	indexes = {}
	live_folders = {output_root}

	def scan_folder(source, destination):
		folders = []
		playlists = []
		child_hashes = []
		playlist_hashes = []
		updated = False
		children = sorted(source.iterdir(), key=lambda path: (natural_sort_key(path.name), path.name))
		for child in children:
			if child == output_root or child.name == 'meta.json':
				continue
			if child.is_dir() and not child.is_symlink():
				nonempty, child_hash, child_updated = scan_folder(child, destination / child.name)
				updated |= child_updated
				if nonempty:
					folders.append(child.name)
					child_hashes.append(child_hash)
			elif child.is_file() and child.suffix.lower() == '.json':
				entry, content = scan_playlist_file(child)
				playlists.append(entry)
				playlist_hashes.append(sha256(content).hexdigest())
				if source != destination:
					copy = destination / child.name
					try:
						existing = copy.read_bytes()
					except FileNotFoundError:
						existing = None
					if existing != content:
						copies[copy] = content
						updated = True

		nonempty = bool(folders or playlists)
		if not nonempty and source != input_root:
			return False, '', False

		live_folders.add(destination)
		index = destination / 'meta.json'
		previous = read_index(index) or {}
		# Include descendant contents so in-place edits and interrupted scans
		# still invalidate the root index even when its listing is unchanged.
		digest = sha256(json.dumps([folders, playlists, child_hashes, playlist_hashes]).encode()).hexdigest()
		meta = {'folders': folders, 'playlists': playlists, 'content_hash': digest}
		updated = (
			updated
			or not isinstance(previous.get('last_updated'), str)
			or any(previous.get(key) != value for key, value in meta.items())
		)
		if updated:
			meta['last_updated'] = last_updated
			indexes[index] = meta
		return nonempty, digest, updated

	scan_folder(input_root, output_root)
	for path, content in copies.items():
		write_playlist_file(path, content)
	for path, index in indexes.items():
		content = json.dumps(index, ensure_ascii=False, indent=2) + '\n'
		write_playlist_file(path, content.encode('utf-8'))
	prune_output(input_root, output_root, live_folders, copied_playlists=input_root != output_root)

def main():
	last_updated = str(int(time()))
	parser = argparse.ArgumentParser(description='Scan music metadata or build saved playlist indexes.')
	parser.add_argument('--playlists', action='store_true', help='Scan saved playlists instead of music')
	parser.add_argument('--deep', action='store_true', help='Read and compare all music tags')
	parser.add_argument('input_dir', type=Path)
	parser.add_argument('output_dir', type=Path)
	args = parser.parse_args()

	if args.playlists:
		try:
			scan_playlists(args.input_dir, args.output_dir, last_updated=last_updated)
		except (OSError, ValueError) as error:
			parser.error(str(error))
	else:
		scan_music(args.input_dir, args.output_dir, last_updated=last_updated, deep=args.deep)

if __name__ == '__main__':
	main()
