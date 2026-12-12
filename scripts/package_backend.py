"""Build matching backend/CLI bundles using the checked-out source identity."""

import argparse
import json
import os
from pathlib import Path
import subprocess
import tempfile
import zipfile

from build_metadata import resolve_metadata


HISTORY_TARGETS = ('linux/amd64', 'windows/amd64')
ALL_TARGETS = HISTORY_TARGETS + (
    'linux/arm64', 'windows/arm64', 'darwin/amd64', 'darwin/arm64', 'linux/386', 'windows/386',
)


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument('--output', default='bin/packages')
    parser.add_argument('--targets', nargs='+', choices=ALL_TARGETS, default=HISTORY_TARGETS)
    args = parser.parse_args()
    build(args.output, args.targets)


def build(output, targets):
    root = Path(__file__).resolve().parents[1]
    commit = subprocess.check_output(['git', 'rev-parse', 'HEAD'], cwd=root, text=True).strip()
    metadata = resolve_metadata(os.environ.get('GITHUB_REF', ''), commit)
    output = (root / output).resolve()
    archives = {}
    output.mkdir(parents=True, exist_ok=True)
    flags = ('-s -w -X github.com/GuaiZai233/FrostAgent/internal/buildinfo.Commit=' + commit)
    if metadata['version']:
        flags += ' -X github.com/GuaiZai233/FrostAgent/internal/buildinfo.Version=' + metadata['version']
    for target in targets:
        if target not in ALL_TARGETS:
            raise ValueError('unsupported target: ' + target)
        system, arch = target.split('/')
        extension = '.exe' if system == 'windows' else ''
        with tempfile.TemporaryDirectory(prefix='frostagent-package-') as temporary:
            stage = Path(temporary)
            env = {**os.environ, 'GOOS': system, 'GOARCH': arch, 'CGO_ENABLED': '0'}
            for name, package in [('frostagent', './cmd/app'), ('frostctl', './cmd/frostctl')]:
                subprocess.run(['go', 'build', '-trimpath', '-ldflags', flags,
                                '-o', str(stage / (name + extension)), package],
                               cwd=root, env=env, check=True)
            archive = output / ('frostagent-' + metadata['display_version'] + '-' + system + '-' + arch + '.zip')
            with zipfile.ZipFile(archive, 'w', zipfile.ZIP_DEFLATED) as bundle:
                for binary in sorted(stage.iterdir()):
                    bundle.write(binary, binary.name)
                bundle.write(root / 'docs/frostctl.md', 'frostctl.md')
                bundle.write(root / 'THIRD_PARTY_NOTICES.md', 'THIRD_PARTY_NOTICES.md')
                bundle.writestr('build.json', json.dumps({**metadata, 'target': target}, indent=2))
            print(archive)
            archives[target] = archive
    return metadata, archives


if __name__ == '__main__':
    main()
