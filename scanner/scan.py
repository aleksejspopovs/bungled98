import argparse
import json
import re

from pathlib import Path
from tempfile import TemporaryDirectory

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

def scan_music(music_root, meta_root):
	assert music_root.is_dir()
	meta_root.mkdir(exist_ok=True)

	folders = []
	songs = []
	for child in music_root.iterdir():
		if child.is_dir():
			folders.append(child.name)
		elif is_song(child.name):
			songs.append(child.name)

	folders.sort(key=natural_sort_key)

	songs_with_meta = [
		{'name': name, 'tags': scan_song(music_root / name)}
		for name in songs
	]
	songs_with_meta.sort(key=song_sorting_key)

	total_songs = len(songs_with_meta)

	nonempty_folders = []
	for folder in folders:
		folder_songs = scan_music(music_root / folder, meta_root / folder)
		if folder_songs:
			total_songs += folder_songs
			nonempty_folders.append(folder)

	if total_songs > 0:
		meta = {
			'folders': nonempty_folders,
			'songs': songs_with_meta,
			'total': total_songs,
		}
		meta_path = meta_root / 'meta.json'
		with meta_path.open('w') as meta_file:
			json.dump(meta, meta_file)

	return total_songs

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

def scan_playlists(input_root, output_root):
	input_root = input_root.resolve()
	output_root = output_root.resolve()
	copies = {}
	indexes = {}

	def scan_folder(source, destination):
		folders = []
		playlists = []
		children = sorted(source.iterdir(), key=lambda path: (natural_sort_key(path.name), path.name))
		for child in children:
			if child == output_root or child.name == 'meta.json':
				continue
			if child.is_dir() and not child.is_symlink():
				if scan_folder(child, destination / child.name):
					folders.append(child.name)
			elif child.is_file() and child.suffix.lower() == '.json':
				entry, content = scan_playlist_file(child)
				playlists.append(entry)
				if source != destination:
					copies[destination / child.name] = content

		index = destination / 'meta.json'
		if folders or playlists or source == input_root or index.is_file():
			indexes[index] = {'folders': folders, 'playlists': playlists}
		return bool(folders or playlists)

	scan_folder(input_root, output_root)
	for path, content in copies.items():
		write_playlist_file(path, content)
	for path, index in indexes.items():
		content = json.dumps(index, ensure_ascii=False, indent=2) + '\n'
		write_playlist_file(path, content.encode('utf-8'))

def main():
	parser = argparse.ArgumentParser(description='Scan music metadata or build saved playlist indexes.')
	parser.add_argument('--playlists', action='store_true', help='Scan saved playlists instead of music')
	parser.add_argument('input_dir', type=Path)
	parser.add_argument('output_dir', type=Path)
	args = parser.parse_args()

	if args.playlists:
		try:
			scan_playlists(args.input_dir, args.output_dir)
		except (OSError, ValueError) as error:
			parser.error(str(error))
	else:
		scan_music(args.input_dir, args.output_dir)

if __name__ == '__main__':
	main()
