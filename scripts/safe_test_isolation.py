"""Namespace launcher shared by fake-only uninstall, purge, and cleanup tests."""
import functools
import hashlib
import json
import os
import pathlib
import re
import shutil
import stat


def discover_masks(roots):
    """Find service executables and every hard link in one walk of each root."""
    roots = [pathlib.Path(root) for root in roots]
    names = {'docker', 'systemctl', 'launchctl', 'curl'}
    candidates, identities, required, directories = [], {}, [], []
    def fail(error):
        raise ValueError('not run here: cannot scan service executables: ' + str(error))
    for root in roots:
        for directory, subdirs, files in os.walk(root, onerror=fail):
            # This subtree is replaced by the fixture bind in every launcher.
            if pathlib.Path(directory) == pathlib.Path('/usr/share'):
                subdirs[:] = [name for name in subdirs if name != 'doc']
            directory_info = os.stat(directory)
            directories.append((str(directory), directory_info.st_dev, directory_info.st_ino, directory_info.st_mtime_ns))
            for name in files:
                path = pathlib.Path(directory) / name
                info = path.lstat()
                if stat.S_ISREG(info.st_mode) and (info.st_nlink > 1 or name in names):
                    candidates.append((str(path), info.st_dev, info.st_ino))
                if name not in names:
                    continue
                info = path.stat()
                if not stat.S_ISREG(info.st_mode):
                    continue
                resolved = pathlib.Path(os.path.realpath(path))
                if not any(resolved == pathlib.Path(os.path.realpath(root)) or pathlib.Path(os.path.realpath(root)) in resolved.parents for root in roots):
                    raise ValueError('not run here: service executable resolves outside the jail')
                key = (info.st_dev, info.st_ino)
                if key in identities and identities[key] != name:
                    raise ValueError('service executables share identity')
                identities[key] = name
                required.append((str(path), info.st_dev, info.st_ino, str(resolved)))
                candidates.append((str(resolved), info.st_dev, info.st_ino))
    aliases = {}
    for directory, dev, ino, _ in directories:
        aliases.setdefault((dev, ino), []).append(directory)
    masks = set()
    for path, dev, ino in candidates:
        fake = identities.get((dev, ino))
        if not fake:
            continue
        masks.add((path, dev, ino, fake))
        parent_info = os.stat(os.path.dirname(path))
        for directory in aliases.get((parent_info.st_dev, parent_info.st_ino), ()):
            alternate = os.path.join(directory, os.path.basename(path))
            info = os.lstat(alternate)
            if stat.S_ISREG(info.st_mode) and (info.st_dev, info.st_ino) == (dev, ino):
                masks.add((alternate, dev, ino, fake))
    masks = sorted(masks)
    for path, dev, ino, mtime in directories:
        info = os.stat(path)
        if (info.st_dev, info.st_ino, info.st_mtime_ns) != (dev, ino, mtime):
            raise ValueError('not run here: service inventory changed during discovery: ' + path)
    # /lib and /lib64 can expose directories already covered through /usr.
    # Keep each mount root and one path per underlying directory identity.
    unique, seen = [], set()
    root_paths = {str(root) for root in roots}
    for entry in directories:
        identity = entry[1:3]
        if identity not in seen or entry[0] in root_paths:
            unique.append(entry)
        seen.add(identity)
    return masks, sorted(set(required)), unique


@functools.lru_cache(maxsize=1)
def host_masks():
    before = service_mounts()
    masks, required, directories = discover_masks([pathlib.Path('/usr'), pathlib.Path('/lib'), pathlib.Path('/lib64')])
    if service_mounts() != before:
        raise ValueError('not run here: service mounts changed during discovery')
    return masks, required, directories, before


def service_mounts():
    mounts = []
    for line in pathlib.Path('/proc/self/mountinfo').read_text().splitlines():
        before, _, after = line.partition(' - ')
        fields, filesystem = before.split(), after.split()
        point = fields[4]
        if any(point == root or point.startswith(root + '/') for root in ('/usr', '/lib', '/lib64')):
            mounts.append((fields[2], fields[3], point, filesystem[0], filesystem[1]))
    return sorted(mounts)

ABSOLUTE_SERVICE_COMMAND = re.compile(r"(?<![\w$])(?<!\+')/(?:[A-Za-z0-9._-]+/)*(?:docker|launchctl|systemctl)(?=[\s\"'`;|&)]|$)")
CONSTRUCTED_SERVICE_COMMAND = re.compile(r"(?:join\s*\(\s*['\"]/[^\n]*?[,/]\s*['\"]|['\"]/[^\n]*?['\"]\s*(?:\+\s*['\"][^\n]*?['\"]\s*)*\+\s*['\"])(?:docker|launchctl|systemctl)['\"]")
CONSTRUCTED_SERVICE_CALL = re.compile(r"(?m)(?:(?:subprocess\.(?:run|call|Popen|check_output|check_call)|os\.exec\w*)\s*\([^\n]*|^\s*(?:exec\s+)?[\"']?\$[\w{}]+)(?:/|['\"]/)(?:docker|launchctl|systemctl)(?:['\"\s,)]|$)")


def check_sources(paths):
    # Paths to Docker or launchctl may only be discovered through the fake-only PATH.
    for path in paths:
        source = path.read_text()
        if ABSOLUTE_SERVICE_COMMAND.search(source) or CONSTRUCTED_SERVICE_COMMAND.search(source) or CONSTRUCTED_SERVICE_CALL.search(source):
            raise ValueError("absolute Docker or launchctl path in " + str(path))
    for sample in ('/usr/bin/docker run', 'subprocess.run(["/opt/bin/launchctl", "print"])', '/usr/bin/systemctl status', "os.path.join('/usr/bin', 'docker')", "'/usr/bin/' + 'systemctl'", "'/usr/' + 'bin/' + 'docker'", "subprocess.run([prefix+'/docker'])", 'exec "$prefix/docker"'):
        if not (ABSOLUTE_SERVICE_COMMAND.search(sample) or CONSTRUCTED_SERVICE_COMMAND.search(sample) or CONSTRUCTED_SERVICE_CALL.search(sample)):
            raise ValueError("absolute-command canary failed")


def write_launcher(path):
    work = path.parent / 'work'
    canaries = work / 'mask-canaries'
    canaries.mkdir(parents=True, exist_ok=True)
    if not (canaries / 'docker').exists():
        shutil.copyfile('/usr/bin/true', canaries / 'docker')
        (canaries / 'docker').chmod(0o700)
    if not (canaries / 'alternate').exists():
        os.link(canaries / 'docker', canaries / 'alternate')
    if not (canaries / 'linked').is_symlink():
        (canaries / 'linked').symlink_to('docker')
    masks, required, directories, mounts = host_masks()
    info = (canaries / 'docker').stat()
    fixture = [('/usr/share/doc/' + name, info.st_dev, info.st_ino, 'docker') for name in ('docker', 'alternate')]
    manifest = json.dumps({'masks': masks + fixture, 'required': required, 'directories': directories, 'mounts': mounts}, separators=(',', ':')).encode()
    (work / 'mask-manifest.json').write_bytes(manifest)
    digest = hashlib.sha256(manifest).hexdigest()
    launcher = '''#!/bin/sh
set -eu
jail="$1"; work="$2"; override="$3"; shift 3
mount --make-rprivate /
marker=$(/usr/bin/cat /proc/sys/kernel/random/uuid)
printf "%s" "$marker" > "$work/isolation-marker"
ip link delete tunl0 2>/dev/null || true
ip link set lo up
mount --bind "$jail" "$jail"
for dir in usr lib lib64; do mount --rbind "/$dir" "$jail/$dir"; mount -o remount,bind,ro "$jail/$dir"; done
mount --bind "$work/mask-canaries" "$jail/usr/share/doc"
/usr/bin/python3 - "$jail" "$work" __MANIFEST_DIGEST__ <<'PYMASK'
import hashlib, json, os, pathlib, stat, subprocess, sys
jail, work = map(pathlib.Path, sys.argv[1:3])
raw = (work / 'mask-manifest.json').read_bytes()
if hashlib.sha256(raw).hexdigest() != sys.argv[3]:
    raise SystemExit('not run here: mask inventory changed')
manifest = json.loads(raw)
entries = manifest['masks']
paths = {entry[0] for entry in entries}
mounts = []
for line in pathlib.Path('/proc/self/mountinfo').read_text().splitlines():
    before, _, after = line.partition(' - ')
    fields, filesystem = before.split(), after.split()
    point = fields[4]
    if any(point == root or point.startswith(root + '/') for root in ('/usr', '/lib', '/lib64')):
        mounts.append([fields[2], fields[3], point, filesystem[0], filesystem[1]])
if sorted(mounts) != manifest['mounts']:
    raise SystemExit('not run here: service mounts changed')
for path, dev, ino, mtime in manifest['directories']:
    info = (jail / path.lstrip('/')).stat()
    if (info.st_dev, info.st_ino, info.st_mtime_ns) != (dev, ino, mtime):
        raise SystemExit('not run here: service inventory directory changed: ' + path)
for path, dev, ino, resolved in manifest['required']:
    source = jail / path.lstrip('/')
    info = source.stat()
    current = os.path.realpath(source)
    if current.startswith(str(jail) + '/'):
        current = os.path.realpath('/' + current[len(str(jail)) + 1:])
    if (info.st_dev, info.st_ino) != (dev, ino) or current != resolved or resolved not in paths:
        raise SystemExit('not run here: required service executable changed or is unmasked')
for path, dev, ino, fake in entries:
    target = jail / path.lstrip('/')
    info = target.lstat()
    if not stat.S_ISREG(info.st_mode) or (info.st_dev, info.st_ino) != (dev, ino):
        raise SystemExit('not run here: mask target changed: ' + path)
for path, _, _, fake in entries:
    subprocess.run(['/usr/bin/mount', '--bind', str(work / 'fakebin' / fake), str(jail / path.lstrip('/'))], check=True)
PYMASK
mount -t proc proc "$jail/proc"
mount --bind /dev/null "$jail/dev/null"
mount --bind "$work" "$jail/work"
mount -o remount,bind,ro "$jail"
chroot "$jail" /usr/bin/setpriv --bounding-set=-sys_admin --no-new-privs /usr/bin/env -i HOME=/work/home TMPDIR=/work/tmp PATH=/work/fakebin /bin/sh /work/canary.sh
exec chroot "$jail" /usr/bin/setpriv --bounding-set=-sys_admin --no-new-privs /usr/bin/env -i HOME=/work/home TMPDIR=/work/tmp PATH=/work/fakebin GO=/work/fakebin/go-verdict BLERG_SAFE_TEST_NAMESPACE=1 BLERG_SAFE_TEST_MARKER="$marker" BLERG_RUNNER_DAEMON_STATE_DIR="$override" "$@"
'''
    path.write_text(launcher.replace('__MANIFEST_DIGEST__', digest))
    path.chmod(0o700)


def namespace_command(launcher, jail, work, override, *command):
    return ["/usr/bin/unshare", "--user", "--map-root-user", "--mount", "--net", "--pid", "--fork", "/bin/sh", str(launcher), str(jail), str(work), override, *command]
