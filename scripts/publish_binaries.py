"""Publish native ZIPs as platform-selectable OCI artifacts, not container images."""

import os
from pathlib import Path
import subprocess
import tempfile

from ghcr_cleanup import BINARY_REGISTRY, REPOSITORY
from package_backend import ALL_TARGETS, HISTORY_TARGETS, build


DESTINATION = 'ghcr.io/' + BINARY_REGISTRY
ARTIFACT_TYPE = 'application/vnd.frostagent.bundle.v1'


def current_main(commit):
    line = subprocess.check_output(
        ['git', 'ls-remote', '--exit-code', 'origin', 'refs/heads/main'], text=True)
    return line.split() == [commit, 'refs/heads/main']


def publish(directory, metadata, archives):
    commit = metadata['commit']
    version = metadata['version']
    targets = ALL_TARGETS if version or current_main(commit) else HISTORY_TARGETS
    if not set(targets).issubset(archives):
        raise ValueError('Incomplete platform set; refusing publication')

    def oras(*args):
        subprocess.run(['oras', *args], cwd=directory, check=True)

    annotations = ['--artifact-type', ARTIFACT_TYPE,
                   '--annotation', f'org.opencontainers.image.source=https://github.com/{REPOSITORY}',
                   '--annotation', f'org.opencontainers.image.revision={commit}']
    for target in targets:
        oras('push', '--oci-layout', *annotations, '--artifact-platform', target,
             'layout:' + target.replace('/', '-'), archives[target].name + ':application/zip')

    def push_index(name, platforms, tags):
        # Only copy the completed graph. Local platform tags never reach GHCR.
        oras('manifest', 'index', 'create', '--oci-layout', *annotations, 'layout:' + name,
             *(target.replace('/', '-') for target in platforms))
        oras('cp', '--from-oci-layout', 'layout:' + name, DESTINATION + ':' + tags)

    if version:
        push_index('release', ALL_TARGETS, 'v' + version)
        return

    # Both indexes reference the same amd64 manifests. Once main moves, the
    # SHA root keeps just those two platforms reachable for the history window.
    push_index('history', HISTORY_TARGETS, 'sha-' + commit)
    if targets == ALL_TARGETS and current_main(commit):
        push_index('current', ALL_TARGETS, 'main,latest')


def main():
    ref = os.environ['GITHUB_REF']
    if ref != 'refs/heads/main' and not ref.startswith('refs/tags/v'):
        raise ValueError('Expected a main or version tag push')
    commit = subprocess.check_output(['git', 'rev-parse', 'HEAD'], text=True).strip()
    # A queued run may already be superseded before compilation starts.
    targets = ALL_TARGETS if ref.startswith('refs/tags/') or current_main(commit) else HISTORY_TARGETS
    with tempfile.TemporaryDirectory(prefix='frostagent-oci-') as tmp:
        metadata, archives = build(Path(tmp), targets)
        publish(tmp, metadata, archives)


if __name__ == '__main__':
    main()
