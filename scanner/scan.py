import argparse
import json
import re

from functools import cache
from hashlib import sha256
from io import BytesIO
from os.path import relpath
from pathlib import Path
from tempfile import TemporaryDirectory
from time import time

import mutagen
from mutagen.easyid3 import EasyID3
from mutagen.easymp4 import EasyMP4Tags
from mutagen.flac import FLAC
from mutagen.id3 import ID3, PictureType
from mutagen.mp4 import MP4Tags
from PIL import Image

IMAGE_EXTENSIONS = {'.jpg', '.jpeg', '.jpe', '.png', '.gif', '.bmp'}
NATIVE_COVER_EXTENSIONS = {'JPEG': '.jpg', 'PNG': '.png'}
CONVERTED_COVER_FORMATS = {'GIF', 'BMP'}
COVER_SCAN_VERSION = 2
EXTRACTED_COVER = re.compile(r'[0-9a-f]{64}\.(?:jpg|png)')
ART_FOLDER = re.compile(r'(?:^|[\W_])(?:album[\W_]*art|art|artwork|artworl|covers?|scans?|images?|info[\W_]*files)$', re.I)
DISC_FOLDER = re.compile(
	r'^\s*(?:cd|disc|disk|lp|dvd|sacd)\s*$'
	r'|(?:^\s*|[\[(])(?:cd|disc|disk|lp|dvd|sacd)[\s._-]*(?:\d+|[ivxl]+)\b',
	re.I,
)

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

def song_tags(audio):
	tags = audio.tags if audio is not None else None
	if tags is None:
		return {}
	getters = None
	if isinstance(tags, ID3):
		getters = EasyID3.Get
	elif isinstance(tags, MP4Tags):
		getters = EasyMP4Tags.Get

	result = {}
	for key in ('artist', 'album', 'title', 'tracknumber', 'date'):
		try:
			value = getters[key](tags, key) if getters is not None else tags[key]
		except KeyError:
			continue
		if (value := flatten_tags(value)) is not None:
			result[key] = value
	return result

def cover_image(source):
	try:
		with Image.open(source, formats=('JPEG', 'PNG', 'GIF', 'BMP')) as image:
			# A scan this wide is usually an unfolded sleeve or booklet spread.
			if 4 * image.width >= 7 * image.height:
				return None
			return image.width, image.height, image.format
	except (OSError, Image.DecompressionBombError):
		return None

def artwork_files(folder, *, inside_artwork=False):
	for child in folder.iterdir():
		if child.is_file() and child.suffix.lower() in IMAGE_EXTENSIONS:
			yield child
		elif not child.is_symlink() and child.is_dir() and (inside_artwork or ART_FOLDER.search(child.name)):
			yield from artwork_files(child, inside_artwork=True)

def cover_rank(filename):
	stem = filename.stem.casefold()
	if stem == 'front-crop':
		return 3
	words = set(re.findall(r'[^\W_]+', stem))
	if words & {'back', 'backcover', 'coverback', 'rear', 'inside', 'inner', 'spine', 'tray', 'matrix', 'sticker', 'obi', 'label'}:
		return 0
	if re.search(r'\b(?:inlay|booklet|insert|digipack?|digipak)[\W_]*\d*\b|^ins\d+$', stem) and 'front' not in words:
		return 0
	if words & {'front', 'cover', 'folder', 'fofder', 'packshot', 'frontcover', 'coverfront', 'vaks', 'vāks'} or (
		re.search(r'album[\W_]*art', stem) and 'small' not in stem
	):
		return 2
	if any(re.fullmatch(r'(?:cd|disc|disk|dvd|lp)(?:\d+|s)?|afcd', word) for word in words):
		return 0
	if re.search(r'[\W_]b$', stem):
		return 0
	# Bare scan numbers past the first page usually label the booklet or disc.
	if stem.isdecimal() and int(stem) > 1:
		return 0
	return 1

def local_covers(folder):
	candidates = []
	portrait = []
	for image in sorted(artwork_files(folder)):
		rank = cover_rank(image)
		if not rank or (info := cover_image(image)) is None:
			continue
		width, height, image_format = info
		candidate = (width * height, rank, image, image_format)
		if rank > 1 or min(width, height) / max(width, height) >= 0.7:
			candidates.append(candidate)
		elif image.parent == folder and 0.55 <= width / height < 0.7:
			portrait.append(candidate)
	# A single portrait image next to the tracks can be a cassette cover.
	return candidates or (portrait if len(portrait) == 1 else [])

def embedded_pictures(audio):
	if audio is None:
		return
	if isinstance(audio.tags, MP4Tags):
		for data in audio.tags.get('covr', []):
			yield True, data
		return
	if isinstance(audio, FLAC):
		pictures = audio.pictures
	elif isinstance(audio.tags, ID3):
		pictures = audio.tags.getall('APIC')
	else:
		return
	for picture in pictures:
		if picture.type in (PictureType.COVER_FRONT, PictureType.OTHER):
			yield picture.type == PictureType.COVER_FRONT, picture.data

def jpeg_cover(source, image_format):
	try:
		with Image.open(source, formats=(image_format,)) as image, BytesIO() as output:
			first_frame = image.convert('RGBA')
			background = Image.new('RGB', first_frame.size, 'white')
			background.paste(first_frame, mask=first_frame.getchannel('A'))
			background.save(output, 'JPEG', quality=92)
			return output.getvalue()
	except (OSError, Image.DecompressionBombError):
		return None

def save_cover(data, extension, destination):
	name = sha256(data).hexdigest() + extension
	path = destination / name
	if not path.is_file():
		write_output_file(path, data)
	return ['meta', name]

def extract_cover(audio, destination):
	candidates = []
	for front, data in embedded_pictures(audio):
		if (info := cover_image(BytesIO(data))) is None:
			continue
		width, height, image_format = info
		candidates.append((front, width * height, image_format, data))
	for _, _, image_format, data in sorted(candidates, key=lambda item: item[:2], reverse=True):
		if image_format in CONVERTED_COVER_FORMATS:
			converted = jpeg_cover(BytesIO(data), image_format)
			if converted is None:
				continue
			return save_cover(converted, '.jpg', destination)
		return save_cover(data, NATIVE_COVER_EXTENSIONS[image_format], destination)
	return None

def scan_songs(folder, destination, names, previous, disk_cover, deep):
	state = previous.get('_cover_scan', {})
	reuse_embedded = state.get('version') == COVER_SCAN_VERSION and 'converted_file' not in state
	cached = {song['name']: song for song in previous.get('songs', [])}
	read_tags = deep or set(names) != cached.keys()
	songs = []
	for name in sorted(names):
		previous_song = {} if read_tags else cached[name]
		cover = disk_cover
		read_cover = False
		audio = None
		if disk_cover is None:
			cached_song = previous_song if reuse_embedded else {}
			old_cover = cached_song.get('cover')
			if old_cover is None and 'cover' in cached_song:
				cover = None
			elif (
				isinstance(old_cover, list) and len(old_cover) == 2 and old_cover[0] == 'meta'
				and isinstance(old_cover[1], str) and EXTRACTED_COVER.fullmatch(old_cover[1])
				and (destination / old_cover[1]).is_file()
			):
				cover = old_cover
			else:
				read_cover = True
		read_duration = 'duration_ms' not in previous_song
		if read_tags or read_duration or read_cover:
			audio = mutagen.File(folder / name)
		if read_cover:
			cover = extract_cover(audio, destination)
		song = {'name': name, 'tags': song_tags(audio)} if read_tags else previous_song.copy()
		if read_duration:
			song['duration_ms'] = round(audio.info.length * 1000) if audio is not None else None
		song['cover'] = cover
		songs.append(song)
	return songs

def largest_embedded_cover(destination, names):
	best = None
	largest = 0
	for name in sorted(names):
		if (info := cover_image(destination / name)) is not None:
			width, height, _ = info
			if width * height > largest:
				largest = width * height
				best = ['meta', name]
	return best

def read_index(path):
	try:
		with path.open() as index_file:
			index = json.load(index_file)
	except FileNotFoundError:
		return None
	except ValueError:
		return {}
	return index if isinstance(index, dict) else {}

def prune_output(input_root, output_root, live_folders, *, copied_playlists=False, live_covers=None):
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
			elif (
				live_covers is not None and input_root != output_root
				and EXTRACTED_COVER.fullmatch(child.name) and child not in live_covers
			):
				child.unlink()

		if stale and input_root != output_root and not any(folder.iterdir()):
			folder.rmdir()

	prune(output_root)

def scan_music(music_root, meta_root, *, last_updated, deep=False):
	music_root = music_root.resolve()
	meta_root = meta_root.resolve()
	live_folders = {meta_root}
	live_covers = set()
	find_local_covers = cache(local_covers)

	def find_cover(folder, destination):
		candidates = find_local_covers(folder)
		if folder != music_root and DISC_FOLDER.search(folder.name):
			candidates = candidates + find_local_covers(folder.parent)
		# A manually cropped front panel takes precedence over other scans.
		priority = lambda item: (item[1] == 3, item[0], item[1])
		for _, _, image, image_format in sorted(candidates, key=priority, reverse=True):
			relative = Path(relpath(image, folder)).as_posix()
			if image_format in CONVERTED_COVER_FORMATS:
				converted = jpeg_cover(image, image_format)
				if converted is None:
					continue
				return save_cover(converted, '.jpg', destination), relative
			return ['music', relative], None
		return None, None

	result = scan_music_folder(
		music_root, meta_root, meta_root, live_folders, live_covers, find_cover, last_updated, deep,
	)
	if not meta_root.is_dir():
		meta_root.mkdir(parents=True, exist_ok=True)
	prune_output(music_root, meta_root, live_folders, live_covers=live_covers)
	return result

def scan_music_folder(music_root, meta_root, output_root, live_folders, live_covers, find_cover, last_updated, deep):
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
			music_root / folder, meta_root / folder, output_root, live_folders, live_covers,
			find_cover, last_updated, deep,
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

	disk_cover, converted_file = find_cover(music_root, meta_root) if songs else (None, None)
	songs_with_meta = scan_songs(music_root, meta_root, songs, previous, disk_cover, deep)
	local_art = {song['cover'][1] for song in songs_with_meta if song['cover'] and song['cover'][0] == 'meta'}
	live_covers.update(meta_root / name for name in local_art)

	meta = {
		'folders': nonempty_folders,
		'songs': songs_with_meta,
		'total': total_songs,
	}
	if songs:
		# A converted filesystem cover also points into meta, so remember its
		# origin when deciding whether to reuse embedded art on the next scan.
		meta['_cover_scan'] = {'version': COVER_SCAN_VERSION}
		if converted_file is not None:
			meta['_cover_scan']['converted_file'] = converted_file
	if songs and not nonempty_folders:
		cover = disk_cover or largest_embedded_cover(meta_root, local_art)
		if cover is not None:
			meta['cover'] = cover
	if (
		not child_updated
		and isinstance(previous.get('last_updated'), str)
		and previous.get('cover') == meta.get('cover')
		and previous.get('_cover_scan') == meta.get('_cover_scan')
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

def write_output_file(path, content):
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
		write_output_file(path, content)
	for path, index in indexes.items():
		content = json.dumps(index, ensure_ascii=False, indent=2) + '\n'
		write_output_file(path, content.encode('utf-8'))
	prune_output(input_root, output_root, live_folders, copied_playlists=input_root != output_root)

def main():
	last_updated = str(int(time()))
	parser = argparse.ArgumentParser(description='Scan music metadata or build saved playlist indexes.')
	parser.add_argument('--playlists', action='store_true', help='Scan saved playlists instead of music')
	parser.add_argument('--deep', action='store_true', help='Read and compare all music tags and durations')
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
