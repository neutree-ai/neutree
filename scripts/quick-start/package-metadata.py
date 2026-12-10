#!/usr/bin/env python3
"""Update shared package metadata and freeze control-plane release snapshots."""
import argparse
import base64
from contextlib import contextmanager
import json
import os
import re
from pathlib import PurePosixPath
import time
from urllib.error import HTTPError
from urllib.parse import quote, unquote, urlsplit, urlunsplit
from urllib.request import build_opener, HTTPRedirectHandler, Request
import uuid
import xml.etree.ElementTree as ET

# Release association for independently published Cluster/Engine materials.
PLATFORM_RELEASE_VERSION = 'v1.4.0'

TOKEN = re.compile(r'[A-Za-z0-9_.+-]+\Z')
VERSION = re.compile(r'[A-Za-z0-9_.:+-]+\Z')


def check(condition, message):
    """Reject invalid data before publishing or passing values to the shell."""
    if not condition:
        raise ValueError(message)


def safe_path(path):
    """Accept only relative artifact paths without traversal or URL syntax."""
    check(type(path) is str and re.fullmatch(r'[A-Za-z0-9_./+-]+', path), 'Unsafe package path')
    check(not path.startswith('/') and all(p not in {'', '.', '..'} for p in path.split('/')), 'Unsafe package path')
    return path


def release_version(version):
    """Return the platform release owning a CP or Cluster release tag."""
    match = re.match(r'(v[0-9]+\.[0-9]+\.[0-9]+)(?:-|$)', version or '')
    check(match is not None, 'An explicit platform release version is required')
    return match[1]


def material_version(version):
    """Keep accelerator variants while separating package patch revisions."""
    return re.sub(r'-p[0-9]+(?=-|$)', '', version)


def package_patch(version):
    """Read the package patch counter independently of the upstream engine version."""
    match = re.search(r'-p([0-9]+)(?=-|$)', version)
    return int(match[1]) if match else 0


def material_identity(row, architecture=True):
    """Scope the logical release mapping without dropping architecture or variants."""
    identity = (row['kind'], row['release_version'])
    if row['kind'] == 'cluster': identity += (row['cluster_type'], row['accelerator'])
    else: identity += (row['name'], material_version(row['version']))
    return identity + ((row['arch'],) if architecture else ())


def material_row(row, baseline):
    """Decorate producer rows with their explicitly supplied platform release."""
    value = dict(row)
    if value['kind'] not in {'cluster', 'engine'}: return value
    value.setdefault('release_version', release_version(baseline))
    if value['kind'] == 'cluster':
        match = re.match(r'neutree-cluster-(k8s|ssh)(?:-(.+?))?-v[0-9]', value['path'].rsplit('/', 1)[-1])
        parts = value['id'].removesuffix('-' + value['arch']).split('-', 1)
        value.setdefault('cluster_type', match[1] if match else parts[0])
        value.setdefault('accelerator', (match[2] if match else (parts[1] if len(parts)>1 else None)) or 'none')
    return value


class Metadata:
    """Keep one flat package inventory and select one CP/CLI release context."""

    def __init__(self, rows):
        self.packages = [dict(row) for row in rows]
        self.original = None
        self.validate()

    @classmethod
    def empty(cls):
        """Start the shared source with whichever independent producer finishes first."""
        return cls.parse(b'{"schema_version":1,"packages":[]}\n')

    @classmethod
    def parse(cls, content):
        """Read bounded, duplicate-key-free JSON without executing data."""
        check(len(content) <= 10 * 1024 * 1024 and b'\r' not in content, 'Metadata exceeds 10 MiB or uses non-LF line endings')
        def unique(pairs):
            """Reject duplicate fields instead of accepting the last one."""
            value = {}
            for key, item in pairs:
                check(key not in value, 'Duplicate JSON field: ' + key)
                value[key] = item
            return value
        data = json.loads(content.decode('utf-8'), object_pairs_hook=unique)
        check(type(data) is dict and set(data) == {'schema_version', 'packages'}, 'Invalid metadata root fields')
        check(type(data['schema_version']) is int and data['schema_version'] == 1, 'Unsupported metadata schema')
        result = cls.__new__(cls)
        result.packages, result.original = data['packages'], content
        result.validate()
        return result

    @property
    def contexts(self):
        """Derive release identities from CP records without duplicating stored state."""
        return {(row['edition'], row['vendor'], row['version']) for row in self.packages if row['kind'] == 'controlplane'}

    @property
    def context(self):
        """Disallow ambiguous deployment selection from an aggregate."""
        check(len(self.contexts) == 1, 'Select exactly one control-plane release')
        return next(iter(self.contexts))

    @property
    def baseline(self):
        """Return the selected control-plane version."""
        return self.context[2]

    @property
    def edition(self):
        """Return the selected distribution."""
        return self.context[0]

    @property
    def vendor(self):
        """Return the vendor owning the selected CP/CLI pair."""
        return self.context[1]

    def validate(self):
        """Validate release-local pairing and globally immutable artifact paths."""
        check(type(self.packages) is list, 'Invalid packages array')
        paths, pairs, references, revisions = {}, {}, set(), {}
        for row in self.packages:
            self.validate_row(row, {'cli', 'controlplane', 'tools', 'cluster', 'engine'}, paths)
            if row['kind'] in {'cli', 'controlplane'}:
                key = (row['edition'], row['vendor'], row['version'])
                pair = (row['kind'], row['arch'])
                check(pair not in pairs.setdefault(key, set()), 'Ambiguous CP/CLI architecture')
                pairs[key].add(pair)
                continue
            key = material_identity(row) if row['kind'] in {'cluster', 'engine'} else ('tools', row['arch'])
            check(key not in references, 'Ambiguous release material mapping'); references.add(key)
            if row['kind'] in {'cluster', 'engine'}:
                identity = material_identity(row, False)
                check(revisions.setdefault(identity, row['version']) == row['version'], 'Material architectures must share one revision')
        for pair in pairs.values():
            cp = {arch for kind, arch in pair if kind == 'controlplane'}
            check(cp and cp == {arch for kind, arch in pair if kind == 'cli'}, 'CP and CLI must be paired by edition/vendor/version and architecture')

    @staticmethod
    def validate_row(row, kinds, paths):
        """Check one package and its kind-specific identity fields."""
        check(type(row) is dict and {'kind', 'id', 'path', 'sha256', 'version', 'arch'} <= set(row) <= {'kind', 'id', 'path', 'sha256', 'version', 'arch', 'name', 'bytes', 'label', 'release_version', 'cluster_type', 'accelerator', 'edition', 'vendor'}, 'Invalid package fields')
        for key, value in row.items():
            if key == 'bytes':
                check(type(value) is int and value >= 0, 'Invalid package byte size')
            else:
                check(type(value) is str and value.strip() and value not in {'-', 'TODO', 'TBD'} and not any(ord(c) < 32 or ord(c) == 127 or c == '|' for c in value), 'Empty or unsafe package field: ' + key)
        safe_path(row['path'])
        check(re.fullmatch(r'[a-f0-9]{64}', row['sha256']), 'Invalid package checksum')
        check(row['path'] not in paths or paths[row['path']] == row['sha256'], 'Published path has conflicting content')
        paths[row['path']] = row['sha256']
        check(row['kind'] in kinds, 'Invalid package kind')
        check(TOKEN.fullmatch(row['id']) and ('name' not in row or TOKEN.fullmatch(row['name'])), 'Invalid package identity')
        check(VERSION.fullmatch(row['version']), 'Invalid package version')
        check(row['arch'] in {'amd64', 'arm64'}, 'Invalid package architecture')
        if row['kind'] in {'cli', 'controlplane'}:
            check(row.get('edition') in {'community', 'enterprise'}, 'Missing or invalid edition')
            check(row.get('vendor') in {'smtx', 'arcfra'} and (row['edition'] != 'community' or row['vendor'] == 'smtx'), 'Invalid edition/vendor combination')
            check(re.fullmatch(r'v[0-9][A-Za-z0-9_.+-]*', row['version']), 'Invalid control-plane release version')
            platform = release_version(row['version'])
            if row['kind'] == 'controlplane':
                check(row.get('release_version') == platform, 'Control-plane release association differs from version')
            directory = 'community' if row['edition'] == 'community' else 'enterprise-' + row['vendor']
            parts = row['path'].split('/')
            check(len(parts) >= 4 and parts[-4] == 'controlplane' and parts[-3] == directory and parts[-2] == row['version'], 'CP/CLI path does not match its vendor/version')
        else:
            check('edition' not in row and 'vendor' not in row, 'Shared packages must not declare edition/vendor')
        if row['kind'] == 'engine': check('name' in row, 'Engine requires its API resource name')
        if row['kind'] in {'controlplane', 'cluster', 'engine'}:
            check(type(row.get('release_version')) is str and row['release_version'] == release_version(row['release_version']), 'Material requires its platform release')
        else:
            check('release_version' not in row, 'CLI/tools do not declare a platform release')
        if row['kind'] == 'cluster':
            check(row.get('cluster_type') in {'k8s', 'ssh'} and TOKEN.fullmatch(row.get('accelerator', '')), 'Cluster requires type and accelerator')
        else:
            check('cluster_type' not in row and 'accelerator' not in row, 'Unexpected cluster identity fields')

    def select(self, edition, baseline, vendor='smtx'):
        """Select paired CP/CLI files and only their release's shared materials."""
        key = (edition, vendor, baseline)
        check(key in self.contexts, 'Requested edition/vendor/version is missing')
        platform = release_version(baseline)
        rows = []
        for row in self.packages:
            if row['kind'] in {'cli', 'controlplane'}:
                if (row['edition'], row['vendor'], row['version']) == key: rows.append(row)
            elif row['kind'] == 'tools' or row['release_version'] == platform:
                rows.append(row)
        return Metadata(rows)

    def encode(self):
        """Keep frozen bytes exact; serialize new views deterministically."""
        self.validate()
        if self.original is not None: return self.original
        return (json.dumps({'schema_version': 1, 'packages': self.packages}, ensure_ascii=False, indent=2) + '\n').encode('utf-8')


def merge_metadata(current, additions, baseline=None, edition='enterprise', vendor='smtx'):
    """Replace only current release mappings, preserving frozen files and other releases."""
    additions = [material_row(row, baseline or current.baseline) if row['kind'] in {'cluster','engine'} and 'release_version' not in row else dict(row) for row in additions]
    cp_rows = [row for row in additions if row['kind'] in {'cli', 'controlplane'}]
    if cp_rows:
        check(baseline and edition in {'community', 'enterprise'}, 'CP registration requires edition and version')
        for row in cp_rows:
            row.setdefault('edition', edition); row.setdefault('vendor', vendor); row.setdefault('version', baseline)
            if row['kind'] == 'controlplane': row.setdefault('release_version', release_version(baseline))
            check((row['edition'], row['vendor'], row['version']) == (edition, vendor, baseline), 'CP/CLI registration must use the same release tag')
        arches = {r['arch'] for r in cp_rows}
        check(all({r['kind'] for r in cp_rows if r['arch'] == arch} == {'cli','controlplane'} for arch in arches), 'Register CP/CLI pairs together')
    known = {row['path']: row for row in current.packages}
    for row in additions:
        old = known.get(row['path'])
        if old:
            check(all(old.get(k) == row.get(k) for k in {'kind','sha256','version','arch','name','edition','vendor'}), 'Published package path changed: ' + row['path'])
    shared = [dict(row) for row in current.packages]
    if cp_rows:
        incoming = {(r['kind'], r['edition'], r['vendor'], r['version'], r['arch']): r for r in cp_rows}
        for index, row in enumerate(shared):
            if row['kind'] in {'cli','controlplane'}:
                key = (row['kind'],row['edition'],row['vendor'],row['version'],row['arch'])
                if key in incoming: shared[index] = incoming.pop(key)
        shared.extend(incoming.values())
    data = [r for r in additions if r['kind'] in {'cluster','engine'}]
    for row in data:
        existing = [r for r in current.packages if r['kind'] in {'cluster','engine'} and material_identity(r,False)==material_identity(row,False)]
        previous = next((r for r in existing if r['arch']==row['arch']),None)
        if previous:
            old_order = (material_version(previous['version']), package_patch(previous['version']))
            new_order = (material_version(row['version']), package_patch(row['version']))
            if row['kind']=='cluster':
                order = lambda v: upgrade_order(material_version(v) + '-community') + (package_patch(v),)
                old_order,new_order=order(previous['version']),order(row['version'])
            if new_order < old_order: continue
            if new_order == old_order:
                check(previous['sha256']==row['sha256'], 'Same material revision has conflicting content')
                continue
        if existing and any(r['version'] != row['version'] for r in existing):
            incoming = [r for r in data if material_identity(r,False)==material_identity(row,False)]
            check({r['arch'] for r in incoming} >= {r['arch'] for r in existing}, 'Publish all current architectures together for a new material revision')
        shared = [r for r in shared if not (r['kind'] in {'cluster','engine'} and material_identity(r)==material_identity(row))]
        shared.append(row)
    for row in additions:
        if row['kind']=='tools': shared=[r for r in shared if not(r['kind']=='tools' and r['arch']==row['arch'])]+[row]
    return Metadata(shared)


class PublicationHTTPError(RuntimeError):
    """Keep the HTTP status available without exposing authenticated endpoint URLs."""

    def __init__(self, method, status):
        super().__init__(f'WebDAV {method} failed (HTTP {status})')
        self.status = status


class NoRedirect(HTTPRedirectHandler):
    """Do not forward publisher credentials through redirects."""

    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


class WebDAV:
    """Read release artifacts and update metadata JSON through staged MOVE."""

    def __init__(self, url):
        parts = urlsplit(url)
        check(parts.scheme in {'http', 'https'} and parts.hostname and not parts.query and not parts.fragment, 'Invalid WebDAV endpoint')
        self.headers = {}
        if parts.username is not None:
            value = unquote(parts.username) + ':' + unquote(parts.password or '')
            self.headers['Authorization'] = 'Basic ' + base64.b64encode(value.encode()).decode()
        authority = parts.netloc.rsplit('@', 1)[-1]
        self.root = urlunsplit((parts.scheme, authority, parts.path.rstrip('/'), '', ''))
        self.opener = build_opener(NoRedirect())

    def request(self, method, path='', body=None, headers=None, missing=False):
        """Issue one bounded request and keep authenticated URLs out of error messages."""
        url = self.root + ('/' + quote(path, safe='/+-._') if path else '/')
        all_headers = dict(self.headers)
        all_headers.update(headers or {})
        if body is not None:
            all_headers.setdefault('Content-Type', 'application/octet-stream')
        try:
            return self.opener.open(Request(url, data=body, headers=all_headers, method=method), timeout=120)
        except HTTPError as error:
            code = error.code
            error.close()
            if missing and code == 404:
                return None
            raise PublicationHTTPError(method, code) from None

    def get(self, path, missing=False, limit=10 * 1024 * 1024):
        """Read a bounded metadata or companion file."""
        response = self.request('GET', path, missing=missing)
        if response is None:
            return None
        with response:
            data = response.read(limit + 1)
        check(len(data) <= limit, 'Published file exceeds size limit')
        return data

    def list(self):
        """Discover direct files through WebDAV rather than parsing an HTML index."""
        body = b'<d:propfind xmlns:d="DAV:"><d:prop><d:resourcetype/><d:getcontentlength/></d:prop></d:propfind>'
        with self.request('PROPFIND', body=body, headers={'Depth': '1', 'Content-Type': 'application/xml'}) as response:
            check(response.status == 207, 'WebDAV directory discovery is unavailable')
            try:
                xml = ET.fromstring(response.read(10 * 1024 * 1024))
            except ET.ParseError:
                raise ValueError('Invalid WebDAV directory response') from None
        result = {}
        parent = urlsplit(self.root).path.rstrip('/') + '/'
        for entry in xml.findall('{DAV:}response'):
            href = urlsplit(entry.findtext('{DAV:}href', '')).path
            if not href.startswith(parent):
                continue
            name = unquote(href[len(parent):])
            if not name or '/' in name or entry.find('.//{DAV:}collection') is not None:
                continue
            safe_path(name)
            size = entry.findtext('.//{DAV:}getcontentlength')
            check(size is not None and size.isdigit(), 'Missing WebDAV file size')
            result[name] = int(size)
        return result

    def mkdir(self, path):
        """Create a missing collection, with reads remaining safe during another publisher's lock."""
        path = path.rstrip('/') + '/' if path else ''
        existing = self.request('PROPFIND', path, headers={'Depth': '0'}, missing=True)
        if existing is not None:
            with existing:
                check(existing.status == 207, 'WebDAV collection discovery is unavailable')
            return
        try:
            with self.request('MKCOL', path):
                pass
        except PublicationHTTPError as error:
            if error.status != 405:
                raise
            with self.request('PROPFIND', path, headers={'Depth': '0'}) as response:
                check(response.status == 207, 'WebDAV collection discovery is unavailable')

    @contextmanager
    def locked(self):
        """Use the explicitly accepted best-effort runid marker for metadata updates."""
        self.mkdir('')
        owner = ('/'.join([os.environ.get('GITHUB_REPOSITORY', 'local'), os.environ.get('GITHUB_RUN_ID', str(os.getpid())), os.environ.get('GITHUB_RUN_ATTEMPT', '1')]) + '/' + uuid.uuid4().hex).encode()
        path = 'packageMetadata.json.lock'
        deadline = time.monotonic() + 300
        while True:
            existing = self.get(path, missing=True)
            if existing is None or not existing.strip():
                with self.request('PUT', path, owner):
                    pass
                if self.get(path) == owner:
                    break
            check(time.monotonic() < deadline, 'Metadata runid lock timed out after 5 minutes')
            time.sleep(3)
        try:
            yield
        finally:
            # The marker is deliberately not a strict mutex; never clear another owner.
            if self.get(path, missing=True) == owner:
                with self.request('PUT', path, b''):
                    pass


    def immutable(self, path, content):
        """Keep an existing versioned metadata snapshot unchanged."""
        old = self.get(path, missing=True, limit=max(len(content), 10 * 1024 * 1024))
        if old is not None:
            check(old == content, 'Immutable published file differs: ' + path)
            return
        temporary = path + '.part.' + uuid.uuid4().hex
        with self.request('PUT', temporary, content):
            pass
        check(self.get(temporary, limit=max(len(content), 10 * 1024 * 1024)) == content, 'Published file readback failed')
        destination = self.root + '/' + quote(path, safe='/+-._')
        try:
            with self.request('MOVE', temporary, headers={'Destination': destination, 'Overwrite': 'F'}):
                pass
        except PublicationHTTPError as error:
            if error.status != 412:
                raise
        check(self.get(path, limit=max(len(content), 10 * 1024 * 1024)) == content, 'Immutable published file differs: ' + path)

    def replace(self, path, content):
        """Verify staged metadata before atomically replacing the public inventory."""
        temporary = path + '.part.' + uuid.uuid4().hex
        with self.request('PUT', temporary, content):
            pass
        check(self.get(temporary) == content, 'Temporary metadata readback failed')
        destination = self.root + '/' + quote(path, safe='/+-._')
        with self.request('MOVE', temporary, headers={'Destination': destination, 'Overwrite': 'T'}):
            pass
        check(self.get(path) == content, 'Mutable entrance readback failed')


def upgrade_order(version):
    """Order supported CP release tags without accepting arbitrary downgrade sources."""
    match = re.fullmatch(r'v(\d+)\.(\d+)\.(\d+)(?:-(nightly-\d{8}|alpha\.\d+|beta\.\d+|rc\.\d+))?-(enterprise|community)', version)
    check(match is not None, 'Unsupported upgrade version syntax')
    pre = match[4]
    rank, number = (4, 0) if pre is None else (0, int(pre.split('-')[1])) if pre.startswith('nightly-') else ({'alpha': 1, 'beta': 2, 'rc': 3}[pre.split('.')[0]], int(pre.split('.')[1]))
    return tuple(int(match[i]) for i in (1, 2, 3)) + (rank, number)


def published_checksum(source, filename):
    """Read an individual checksum or the release directory's SHA256SUMS entry."""
    content = source.get(filename + '.sha256', missing=True)
    if content is None:
        parent = PurePosixPath(filename).parent
        sums = str(parent / 'SHA256SUMS') if str(parent) != '.' else 'SHA256SUMS'
        entries = [line.split() for line in source.get(sums).decode().splitlines()]
        matches = [entry for entry in entries if len(entry) >= 2 and PurePosixPath(entry[1].lstrip('*')).name == PurePosixPath(filename).name]
        check(len(matches) == 1, 'Missing or ambiguous SHA256SUMS entry: ' + filename)
        parts = matches[0]
    else:
        parts = content.decode().split()
    check(parts and re.fullmatch(r'[a-f0-9]{64}', parts[0]), 'Invalid published package checksum')
    if len(parts) > 1:
        check(PurePosixPath(parts[1].lstrip('*')).name == PurePosixPath(filename).name, 'Checksum references another package')
    return parts[0]


def artifact_client(client):
    """Use the shared artifact root while retaining publisher authentication."""
    source = WebDAV(client.root.split('/quick-start', 1)[0])
    source.headers = dict(client.headers)
    return source


def read_metadata_url(url):
    """Fetch one bounded metadata snapshot, never exposing URL credentials in errors."""
    parts = urlsplit(url)
    check(parts.scheme in {'http', 'https'} and not parts.query and not parts.fragment, 'Invalid metadata URL')
    parent, name = url.rsplit('/', 1)
    return Metadata.parse(WebDAV(parent).get(unquote(name)))


def collect(source, prefix, kind, baseline=None, package_names=None):
    """Register complete consumable packages; companions stay in the producer directory."""
    safe_path(prefix)
    if kind == 'controlplane':
        check(baseline is not None, 'Control-plane publication requires its exact version')
    else:
        baseline = PLATFORM_RELEASE_VERSION
    files, rows = source.list(), []
    summed = set()
    if 'SHA256SUMS' in files:
        summed = {PurePosixPath(parts[1].lstrip('*')).name for line in source.get('SHA256SUMS').decode().splitlines() if len(parts := line.split()) >= 2}
    for name, size in sorted(files.items()):
        if kind == 'tools':
            if package_names is not None and name not in package_names:
                continue
            match = re.fullmatch(r'quick-start-tools-(.+)-(amd64|arm64)\.tar', name)
            if not match:
                continue
            version, arch = match.groups()
            rows.append({'kind': 'tools', 'id': 'tools-' + arch, 'version': version,
                         'arch': arch, 'path': prefix + '/' + name,
                         'sha256': published_checksum(source, name), 'bytes': size})
            continue
        if name.endswith('.tar.gz'):
            if package_names is not None and name not in package_names: continue
            if name + '.sha256' not in files and name not in summed:
                continue
            if kind == 'controlplane':
                match = re.fullmatch(r'neutree-controlplane-(.+)-(amd64|arm64)\.tar\.gz', name)
                if not match or match[1] != baseline:
                    continue
                identity, version, arch = 'controlplane-' + match[2], match[1], match[2]
            elif kind == 'cluster':
                match = re.fullmatch(r'neutree-cluster-(.+)-(v[0-9].+)-(amd64|arm64)\.tar\.gz', name)
                check(match is not None, 'Unrecognized cluster package filename')
                package_name, version, arch = match.groups()
                identity = package_name.replace('_gpu', '').replace('npu-ascend', 'ascend-') + '-' + arch
            elif kind == 'engine':
                match = re.fullmatch(r'(.+?)-(v[0-9].+)-(amd64|arm64)\.tar\.gz', name)
                if match:
                    package_name, version, arch = match.groups()
                else:
                    match = re.fullmatch(r'(.+?)-(v[0-9].+)\.tar\.gz', name)
                    check(match is not None, 'Unrecognized engine package filename')
                    package_name, version = match.groups()
                    arch = None
                manifests = [name[:-7] + '-manifest.yaml', package_name + '-' + version + '-manifest.yaml', package_name + '-manifest.yaml', 'engine-manifest.yaml']
                manifest = next((manifest for manifest in manifests if manifest in files), None)
                if manifest is None:
                    continue
                if arch is None:
                    platforms = set(re.findall(r'^\s*(?:-\s*)?platform:\s*[\"\x27]?linux/(amd64|arm64)[\"\x27]?\s*$', source.get(manifest).decode(), re.M))
                    check(len(platforms) == 1, 'Legacy Engine package requires one manifest-declared architecture')
                    arch = platforms.pop()
                variant = re.fullmatch(r'v[0-9]+\.[0-9]+\.[0-9]+(?:-(?:rc|alpha|beta)\.?[0-9]+)?(?:-p[0-9]+)?(?:-(.*))?', version)
                suffix = variant[1] if variant else None
                family = {'llama-cpp': 'llama-cpu', 'vllm': 'vllm-nvidia', 'sglang': 'sglang-nvidia'}.get(package_name, package_name)
                if suffix:
                    family = package_name + '-' + ('zcache' if suffix == 'zcache-enabled' else suffix)
                identity = family + '-' + arch
            else:
                continue
            row = {'kind': kind, 'id': identity, 'path': prefix + '/' + name, 'sha256': published_checksum(source, name), 'arch': arch, 'bytes': size, 'version': version}
            if kind != 'controlplane':
                row['label'] = package_name
                row = material_row(row, baseline)
            if kind == 'engine':
                row['name'] = package_name
            rows.append(row)
        elif kind == 'controlplane' and re.fullmatch(r'neutree-cli-(amd64|arm64)', name):
            arch = name.rsplit('-', 1)[-1]
            # This producer builds CP and CLI from the same declared release tag.
            rows.append({'kind': 'cli', 'id': 'cli-' + arch, 'version': baseline, 'arch': arch, 'path': prefix + '/' + name, 'sha256': published_checksum(source, name), 'bytes': size})
    check(any(row['kind'] == kind for row in rows), 'No complete published packages found')
    return rows


def publish(client, additions, baseline=None, edition='enterprise', freeze_prefix=None, vendor='smtx'):
    """Merge the producer's delta and freeze the same bytes, preserving prior releases."""
    with client.locked():
        existing = client.get('packageMetadata.json', missing=True)
        current = Metadata.parse(existing) if existing is not None else Metadata.empty()
        candidate = merge_metadata(current, additions, baseline, edition, vendor)
        payload = candidate.encode()
        if existing != payload:
            client.replace('packageMetadata.json', payload)
        if freeze_prefix:
            safe_path(freeze_prefix)
            release = candidate.select(edition, baseline, vendor)
            artifact = artifact_client(client)
            path = freeze_prefix + '/packageMetadata.json'
            frozen = artifact.get(path, missing=True)
            if frozen is None:
                artifact.immutable(path, payload)
            else:
                view = Metadata.parse(frozen).select(edition, baseline, vendor)
                frozen_base = sorted([r for r in view.packages if r['kind'] in {'cli','controlplane'}], key=lambda r: (r['kind'],r['arch']))
                current_base = sorted([r for r in release.packages if r['kind'] in {'cli','controlplane'}], key=lambda r: (r['kind'],r['arch']))
                check(frozen_base == current_base, 'Frozen CP/CLI differs from this release')
        return candidate


def update_release(args):
    """Resolve the completed producer outputs, update inventory and freeze CP metadata."""
    check((args.edition, args.vendor) in {('enterprise', 'smtx'), ('enterprise', 'arcfra'), ('community', 'smtx')}, 'Unsupported package edition/vendor')
    check(args.source_version and TOKEN.fullmatch(args.source_version), 'An exact published source version is required')
    client = WebDAV(args.server_url)
    version, kind = args.source_version, args.kind
    check(kind in {'controlplane', 'cluster', 'engine', 'tools'}, 'A package kind is required')
    source_url = args.source_url
    if not source_url:
        if kind == 'controlplane':
            check((version.endswith('-community')) == (args.edition == 'community'), 'Control-plane version does not match edition')
            directory = 'community' if args.edition == 'community' else 'enterprise-' + args.vendor
            check(args.controlplane_url, 'Control-plane artifact URL is required')
            source_url = args.controlplane_url.rstrip('/') + '/' + directory + '/' + version
        elif kind == 'cluster':
            check(args.cluster_url, 'Cluster artifact URL is required')
            source_url = args.cluster_url.rstrip('/') + '/' + version
        elif kind == 'engine':
            source_url = args.engine_url
        else:
            source_url = args.server_url
    source = WebDAV(source_url)
    artifact = artifact_client(client)
    root, origin = urlsplit(artifact.root), urlsplit(source.root)
    parent = root.path.rstrip('/') + '/'
    check(root.netloc == origin.netloc and origin.path.startswith(parent), 'Package URLs must share the artifact root')
    prefix = safe_path(unquote(origin.path[len(parent):]))
    baseline = version if kind == 'controlplane' else None
    expected = None
    if kind in {'engine', 'tools'}:
        arches = args.arches.split()
        check(arches and set(arches) <= {'amd64', 'arm64'}, 'Select amd64 and/or arm64')
        if kind == 'tools':
            expected = {f'quick-start-tools-{version}-{arch}.tar' for arch in arches}
        else:
            check(TOKEN.fullmatch(args.engine_name), 'An engine name is required')
            full_version = version + ('-' + args.patch_suffix if args.patch_suffix else '')
            versions = [full_version + '-' + ('ascend-' + suffix if suffix in {'310p', '910b', '910c'} else suffix)
                        for suffix in args.engine_suffixes.split()] or [full_version]
            expected = {f'{args.engine_name}-{item}-{arch}.tar.gz' for item in versions for arch in arches}
    elif kind == 'cluster':
        targets = json.loads(args.cluster_targets)['include']
        expected = {f"neutree-cluster-{row['cluster_type']}-{row['accelerator']}-{version}-{row['arch']}.tar.gz" for row in targets}
    additions = collect(source, prefix, kind, baseline, package_names=expected)
    if expected is not None:
        check(expected and {PurePosixPath(row['path']).name for row in additions} == expected, 'Current material publication is incomplete')
    freeze = prefix if kind == 'controlplane' else None
    publish(client, additions, baseline, edition=args.edition, vendor=args.vendor, freeze_prefix=freeze)
    if os.environ.get('GITHUB_OUTPUT'):
        with open(os.environ['GITHUB_OUTPUT'], 'a') as output:
            output.write('neutree_version=' + (baseline or '') + '\n')
            output.write('metadata_url=' + (args.public_artifact_url.rstrip('/') + '/' + freeze + '/packageMetadata.json' if freeze else '') + '\n')
    print('Updated packageMetadata.json')


def main():
    """Accept producer parameters directly or through the workflow environment."""
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--kind', choices=['controlplane', 'cluster', 'engine', 'tools'], default=os.environ.get('KIND'))
    parser.add_argument('--source-version', default=os.environ.get('SOURCE_VERSION'))
    parser.add_argument('--edition', choices=['community', 'enterprise'], default=os.environ.get('PACKAGE_EDITION', 'enterprise'))
    parser.add_argument('--vendor', choices=['smtx', 'arcfra'], default=os.environ.get('PACKAGE_VENDOR', 'smtx'))
    parser.add_argument('--server-url', default=os.environ.get('QUICK_START_FILE_SERVER_URL'))
    parser.add_argument('--source-url', default=os.environ.get('PACKAGE_SOURCE_URL'))
    parser.add_argument('--controlplane-url', default=os.environ.get('CONTROLPLANE_URL'))
    parser.add_argument('--cluster-url', default=os.environ.get('CLUSTER_URL'))
    parser.add_argument('--engine-url', default=os.environ.get('ENGINE_URL'))
    parser.add_argument('--public-artifact-url', default=os.environ.get('PUBLIC_ARTIFACT_URL', 'http://file.smtx.io/neutree/artifacts'))
    parser.add_argument('--engine-name', default=os.environ.get('ENGINE_NAME', 'vllm'))
    parser.add_argument('--engine-suffixes', default=os.environ.get('ENGINE_SUFFIXES', ''))
    parser.add_argument('--patch-suffix', default=os.environ.get('PATCH_SUFFIX', ''))
    parser.add_argument('--arches', default=os.environ.get('ARCHES', 'amd64 arm64'))
    parser.add_argument('--cluster-targets', default=os.environ.get('CLUSTER_TARGETS', ''))
    update_release(parser.parse_args())


if __name__ == '__main__':
    try:
        main()
    except (ValueError, RuntimeError, OSError, KeyError, TypeError) as error:
        raise SystemExit(str(error)) from None
