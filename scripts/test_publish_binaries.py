"""Exercise the OCI graph locally. No registry login, network, or package writes."""

import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

import publish_binaries as pb


COMMIT = 'a' * 40
FULL = {'linux/amd64', 'windows/amd64', 'linux/arm64', 'windows/arm64',
        'linux/386', 'windows/386', 'darwin/amd64', 'darwin/arm64'}
HISTORY = {'linux/amd64', 'windows/amd64'}


class PublicationTests(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.directory = Path(tmp.name)
        self.archives = {target: self.directory / (target.replace('/', '-') + '.zip') for target in FULL}
        for target, path in self.archives.items():
            path.write_text(target, encoding='utf-8')

    def publish(self, checks, version='', archives=None):
        run = subprocess.run
        copied = []

        def offline(args, **kwargs):
            self.assertEqual(args[0], 'oras')
            if args[1] == 'cp':
                self.assertEqual(args[2], '--from-oci-layout')
                self.assertTrue(args[-1].startswith('ghcr.io/guaizai233/frostagent-binaries:'))
                tags = args[-1].split(':')[1]
                copied.extend(tags.split(','))
                args = [*args[:-1], '--to-oci-layout', 'registry:' + tags]
            else:
                self.assertIn('--oci-layout', args)
            return run(args, stdout=subprocess.DEVNULL, **kwargs)

        with patch.object(pb, 'current_main', side_effect=checks), patch.object(subprocess, 'run', offline):
            pb.publish(self.directory, {'commit': COMMIT, 'version': version},
                       self.archives if archives is None else archives)
        return copied

    def manifest(self, reference):
        return json.loads(subprocess.check_output(
            ['oras', 'manifest', 'fetch', '--oci-layout', 'registry' + reference], cwd=self.directory))

    def platforms(self, tag):
        index = self.manifest(':' + tag)
        self.assertEqual(index['artifactType'], pb.ARTIFACT_TYPE)
        self.assertEqual(index['annotations']['org.opencontainers.image.revision'], COMMIT)
        return {m['platform']['os'] + '/' + m['platform']['architecture']: m['digest']
                for m in index['manifests']}

    def test_main_and_latest_share_eight_platforms_and_history_shares_two_children(self):
        sha = 'sha-' + COMMIT
        self.assertEqual(self.publish([True, True]), [sha, 'main', 'latest'])
        self.assertEqual(self.manifest(':main'), self.manifest(':latest'))
        full = self.platforms('latest')
        self.assertEqual(set(full), FULL)
        self.assertEqual(self.platforms(sha), {t: full[t] for t in HISTORY})
        for target, digest in full.items():
            child = self.manifest('@' + digest)
            self.assertEqual(child['artifactType'], pb.ARTIFACT_TYPE)
            layer, = child['layers']
            self.assertEqual(layer['mediaType'], 'application/zip')
            self.assertEqual(layer['annotations']['org.opencontainers.image.title'], self.archives[target].name)

    def test_release_or_rc_never_moves_latest(self):
        for version in ('1.0.0-rc0', '1.0.0'):
            tag = 'v' + version
            self.assertEqual(self.publish([], version=version), [tag])
            self.assertEqual(set(self.platforms(tag)), FULL)

    def test_superseded_before_or_during_publication_only_keeps_history(self):
        for checks in ([False], [True, False]):
            self.assertEqual(self.publish(checks), ['sha-' + COMMIT])
            self.assertEqual(set(self.platforms('sha-' + COMMIT)), HISTORY)

    def test_build_matrix_is_selected_before_cross_compilation(self):
        for ref, current, expected in [('refs/heads/main', True, FULL),
                                       ('refs/heads/main', False, HISTORY),
                                       ('refs/tags/v1.0.0-rc0', False, FULL)]:
            with self.subTest(ref=ref, current=current), patch.dict(pb.os.environ, GITHUB_REF=ref), \
                    patch.object(subprocess, 'check_output', return_value=COMMIT), \
                    patch.object(pb, 'current_main', return_value=current), \
                    patch.object(pb, 'build', return_value=({}, {})) as build, patch.object(pb, 'publish'):
                pb.main()
                self.assertEqual(set(build.call_args.args[1]), expected)

    def test_missing_platform_prevents_publication(self):
        del self.archives['linux/arm64']
        with self.assertRaisesRegex(ValueError, 'Incomplete platform set'):
            self.publish([True])

    def test_workflow_serializes_writes_and_does_not_upload_actions_artifacts(self):
        workflow = (Path(__file__).resolve().parents[1] / '.github/workflows/binaries.yml').read_text()
        self.assertEqual(workflow.count('group: ghcr-frostagent-binaries-maintenance'), 2)
        self.assertEqual(workflow.count('queue: max'), 2)
        self.assertEqual(workflow.count('cancel-in-progress: false'), 2)
        self.assertEqual(workflow.count('ghcr_cleanup.py --binaries --apply'), 2)
        self.assertNotIn('upload-artifact', workflow)
        self.assertIn("github.event_name == 'push' && !github.event.deleted", workflow)


if __name__ == '__main__':
    unittest.main()
