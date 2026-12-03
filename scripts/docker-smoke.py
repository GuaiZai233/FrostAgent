"""Verify Docker management publication and authentication with isolated data."""

import argparse
import http.client
import json
import os
import re
import sqlite3
import socket
import subprocess
import tempfile
import time
import uuid
from contextlib import closing
from pathlib import Path

from docker_ws_smoke import UPGRADE, check_adapter_websocket, check_management_websocket, check_real_websocket_auth
from docker_local_panel_smoke import http_request, validate_test_data_mount


CLIENT = r"""
import http.client, json, socket, sys
request = json.load(sys.stdin)
try:
    connection = socket.create_connection((request['host'], request['port']), timeout=3)
except (ConnectionRefusedError, TimeoutError):
    print(json.dumps({'status': 0, 'body': ''}))
    sys.exit(0)
body = json.dumps(request['payload']) if request.get('payload') is not None else ''
headers = {'Host': '127.0.0.1:11024', 'Connection': 'close',
           'Content-Type': 'application/json', 'Content-Length': str(len(body.encode()))}
headers.update(request.get('headers', {}))
raw = request['method'] + ' ' + request['path'] + ' HTTP/1.1\r\n'
raw += ''.join(key + ': ' + value + '\r\n' for key, value in headers.items())
connection.sendall((raw + '\r\n' + body).encode())
response = http.client.HTTPResponse(connection)
response.begin()
data = '' if response.status == 101 else response.read().decode()
print(json.dumps({'status': response.status, 'body': data}))
connection.close()
"""
PUBLIC_ORIGIN = 'https://frostagent.example.com'
FORWARDED = {'Host': 'frostagent.example.com', 'Origin': PUBLIC_ORIGIN,
             'X-Forwarded-Proto': 'https', 'X-Forwarded-For': '198.51.100.20',
             'Cf-Access-Authenticated-User-Email': 'synthetic@example.invalid'}
BOOTSTRAP_TOKEN = 'synthetic-docker-bootstrap-control-token'
IMAGE = os.environ.get('FROSTAGENT_SMOKE_IMAGE', 'frostagent:local')


def command(*args, env=None):
    return subprocess.check_output(args, text=True, encoding='utf-8', env=env).strip()


def render(root, project, *files, env=None):
    source = ('docker', 'compose', '-p', project, '--env-file', os.devnull)
    for file in files:
        source += ('-f', str(root / file))
    return json.loads(command(*source, 'config', '--format', 'json', env=env))


def inspect(container):
    return json.loads(command('docker', 'inspect', container))[0]


def client(container, host, port, path='/', payload=None, headers=None, method=None):
    data = {'host': host, 'port': port, 'path': path, 'payload': payload,
            'headers': headers or {}, 'method': method or ('POST' if payload is not None else 'GET')}
    result = subprocess.run(('docker', 'exec', '-i', container, 'python', '-c', CLIENT),
                            input=json.dumps(data), capture_output=True, text=True,
                            encoding='utf-8', check=True, timeout=15)
    return json.loads(result.stdout)


def helper(name, network):
    return command('docker', 'run', '--detach', '--name', name, '--network', network,
                   'python:3.13-alpine', 'sleep', '1800')


def published_websocket(port, path, headers):
    with socket.create_connection(('127.0.0.1', port), timeout=5) as connection:
        connection.sendall(f'GET {path} HTTP/1.1\r\nHost: localhost\r\n'.encode() +
                           ''.join(f'{k}: {v}\r\n' for k, v in headers.items()).encode() + b'\r\n')
        response = http.client.HTTPResponse(connection)
        response.begin()
        return {'status': response.status}


def remove(container):
    if container:
        command('docker', 'rm', '--force', container)


def wait_ready(read):
    deadline = time.monotonic() + 60
    while time.monotonic() < deadline:
        result = read('/')
        if result['status'] == 200:
            assert '<html' in result['body'].lower(), 'embedded frontend missing'
            return result['body']
        time.sleep(0.2)
    raise AssertionError('origin did not become ready')


def exercise_image_run():
    """Verify the image's defaults without Compose or a shared namespace relay."""
    project = 'frostagent-run-smoke-' + uuid.uuid4().hex[:12]
    volume = project + '-data'
    app = None
    command('docker', 'volume', 'create', volume)
    try:
        def start(token):
            return command('docker', 'run', '--detach', '--name', project,
                           '--publish', '127.0.0.1::11024', '--volume', volume + ':/app/data',
                           '--env', 'FROSTAGENT_BOOTSTRAP_CONTROL_TOKEN=' + token, IMAGE)

        app = start('')
        for _ in range(30):
            result = subprocess.run(('docker', 'exec', '--user', '0', app, 'frostctl', 'instance', 'list', '--output', 'json'), capture_output=True, text=True)
            if result.returncode == 0:
                break
            time.sleep(1)
        else:
            raise AssertionError('local IPC did not become ready without an HTTP token')
        initialized = subprocess.run(('docker', 'exec', '--user', '0', '-i', app, 'frostctl', 'config', 'secret', 'set', 'MCP_CONTROL_TOKEN', '--scope', 'global', '--stdin'), input=BOOTSTRAP_TOKEN, text=True, capture_output=True)
        assert initialized.returncode == 0, initialized.stderr

        def read(path='/', payload=None, headers=None):
            port = int(command('docker', 'port', app, '11024/tcp').rsplit(':', 1)[1])
            return http_request('127.0.0.1', port, path, payload, headers)

        wait_ready(read)
        bearer = {'Authorization': 'Bearer ' + BOOTSTRAP_TOKEN}
        assert read('/api/instances')['status'] == 401
        assert read('/api/instances', headers={'Authorization': 'Bearer incorrect'})['status'] == 401
        created = read('/api/instances', {'name': 'Synthetic image run'}, bearer)
        assert created['status'] == 200, created
        instance_id = json.loads(created['body'])['id']
        command('docker', 'stop', app)
        assert inspect(app)['State']['ExitCode'] == 0
        remove(app)
        app = None
        app = start('synthetic-replacement-bootstrap-token')
        wait_ready(read)
        instances = read('/api/instances', headers=bearer)
        assert instances['status'] == 200, instances
        assert json.loads(instances['body'])['instances'][0]['id'] == instance_id
        assert read('/api/instances', headers={
            'Authorization': 'Bearer synthetic-replacement-bootstrap-token'})['status'] == 401
        print('PASS: docker run default port, required initialization, token auth and persisted SQL credential')
    finally:
        remove(app)
        command('docker', 'volume', 'rm', volume)




def exercise(root, temporary, host_mode=False):
    project = 'frostagent-smoke-' + uuid.uuid4().hex[:12]
    env = {**os.environ, 'TUNNEL_TOKEN': 'synthetic-unusable-test-token'}
    source = ('compose.host.yaml',) if host_mode else ('compose.yaml', 'compose.cloudflare.yaml')
    config = render(root, project, *source, env=env)
    validate_test_data_mount(config)
    for kind in ('volumes', 'networks'):
        for resource in config.get(kind, {}).values():
            if resource.get('external') or not resource['name'].startswith(project + '_'):
                raise ValueError('smoke requires project-scoped resources')
    service = config['services']['frostagent']
    service['image'] = os.environ.get('FROSTAGENT_HOST_SMOKE_IMAGE', 'frostagent:host') if host_mode else IMAGE
    service['restart'] = 'no'
    # Legacy application environment variables must not override SQL/default listeners.
    service['environment'] = {'LISTEN_ADDR': '0.0.0.0:9999', 'WS_LISTEN_ADDR': '0.0.0.0:9998',
                              'FROSTAGENT_BOOTSTRAP_CONTROL_TOKEN': BOOTSTRAP_TOKEN}
    if host_mode:
        assert not service.get('ports'), 'host mode must not pretend to publish ports'
        assert service['network_mode'] == 'host'
        assert service['build']['args']['DOCKER_WS_LISTEN_ADDR'] == '127.0.0.1:11023'
        assert service['build']['args']['DOCKER_LISTEN_ADDR'] == '127.0.0.1:11024'
        assert service['build']['args']['DOCKER_MANAGEMENT_LOOPBACK_ONLY'] == 'true'
    else:
        assert {int(p['target']) for p in service['ports']} == {11024, 11023}
        assert all(p['host_ip'] == '127.0.0.1' for p in service['ports'])
        service['ports'] = [{'target': p, 'published': '0', 'host_ip': '127.0.0.1',
                             'protocol': 'tcp'} for p in (11024, 11023, 1235)]
        connector = config['services']['cloudflared']
        assert connector['network_mode'] == 'service:frostagent'
        assert connector['depends_on']['frostagent']['restart']
        assert not connector.get('ports')
        # Run the real connector image without opening any external tunnel.
        connector['command'], connector['restart'] = ['version'], 'no'
    path = Path(temporary) / (project + '.json')
    path.write_text(json.dumps(config), encoding='utf-8')
    compose = ('docker', 'compose', '-p', project, '-f', str(path))
    origin = peer = None
    try:
        command(*compose, 'up', '--detach', '--no-build')
        app = command(*compose, 'ps', '--quiet', 'frostagent')
        origin = helper(project + '-origin', 'host' if host_mode else 'container:' + app)
        if host_mode:
            command('docker', 'network', 'create', project + '-peer')
            peer = helper(project + '-peer', project + '-peer')
            network = json.loads(command('docker', 'network', 'inspect', project + '-peer'))[0]
            remote_host = network['IPAM']['Config'][0]['Gateway']
        else:
            peer = helper(project + '-peer', project + '_default')
            remote_host = 'frostagent'
            actual = inspect(app)
            assert actual['HostConfig']['PortBindings']['11024/tcp'][0]['HostIp'] == '127.0.0.1'
            connector_id = command(*compose, 'ps', '--all', '--quiet', 'cloudflared')
            assert inspect(connector_id)['HostConfig']['NetworkMode'] == 'container:' + app

        def read(path, payload=None, headers=None):
            return client(origin, '127.0.0.1', 11024, path, payload, headers)

        management_token = BOOTSTRAP_TOKEN

        def api(path, payload=None, headers=None):
            result = read(path, payload, {'Authorization': 'Bearer ' + management_token, **(headers or {})})
            assert result['status'] == 200, (path, result)
            return json.loads(result['body'])

        html = wait_ready(read)
        if not host_mode:
            management_port = int(command(*compose, 'port', 'frostagent', '11024').rsplit(':', 1)[1])

            def published_read(path='/', payload=None, headers=None):
                return http_request('127.0.0.1', management_port, path, payload, headers)

            wait_ready(published_read)
            for credentials in ({}, {'Authorization': 'Bearer incorrect'}):
                assert published_read('/api/instances', headers=credentials)['status'] == 401
                assert published_read('/api/storage', headers=credentials)['status'] == 401
            assert published_read('/api/instances', headers={
                'Authorization': 'Bearer ' + BOOTSTRAP_TOKEN})['status'] == 200
        asset = re.search(r'<script[^>]+src="([^"]+)"', html)
        assert asset and read(asset.group(1))['status'] == 200
        assert read('/api/instances', headers=FORWARDED)['status'] == 403
        settings = api('/api/instances/global/backup/settings')
        settings['settings'].update({'HTTP_ALLOWED_ORIGINS': PUBLIC_ORIGIN,
                                     'WS_ALLOWED_ORIGINS': PUBLIC_ORIGIN})
        assert api('/api/instances/global/import/settings', settings).get('success')
        # Allowed Host/Origin and forwarding do not replace management authentication.
        assert api('/api/instances', headers=FORWARDED)['instances'] == []
        assert read('/api/storage', headers=FORWARDED)['status'] == 401
        assert read('/', headers={**FORWARDED, 'Host': 'attacker.example'})['status'] == 403
        assert read('/', headers={**FORWARDED, 'Origin': 'https://attacker.example'})['status'] == 403
        assert command(*compose, 'exec', '-T', 'frostagent', 'id', '-u') == '10001'
        instance = api('/api/instances', {'name': 'Docker smoke'}, FORWARDED)
        assert not instance.get('error'), instance
        instance_id = instance['id']
        assert api(f'/instances/{instance_id}/frostagent.v1.SettingsService/UpdateEnvVar',
                   {'key': 'MCP_CONTROL_TOKEN', 'value': 'synthetic-control-token'}, FORWARDED).get('success')
        management_token = 'synthetic-control-token'
        assert read('/api/instances', headers=FORWARDED)['status'] == 401
        if not host_mode:
            for endpoint in ('/api/instances/global/backup/settings', '/api/storage',
                             f'/instances/{instance_id}/frostagent.v1.SettingsService/ListEnvVars',
                             f'/instances/{instance_id}/frostagent.v1.MCPService/ListMCPServers'):
                payload = {} if '/frostagent.v1.' in endpoint else None
                assert published_read(endpoint, payload, {
                    'Authorization': 'Bearer synthetic-control-token'})['status'] == 200, endpoint
            assert published_read('/api/instances', headers={
                'Authorization': 'Bearer ' + BOOTSTRAP_TOKEN})['status'] == 401
        assert api(f'/api/instances/{instance_id}/enable', {'enabled': True}, FORWARDED).get('success')
        expected_version = os.environ.get('FROSTAGENT_EXPECTED_VERSION')
        if expected_version:
            overview = api(f'/instances/{instance_id}/frostagent.v1.BotStatusService/GetOverview', {}, FORWARDED)
            assert overview.get('version') == expected_version, overview
        rpc = f'/instances/{instance_id}/frostagent.v1.SettingsService/ListEnvVars'
        assert read(rpc, {}, {**FORWARDED, 'Authorization': 'Bearer ' + management_token})['status'] == 200

        management = [('/', 'GET', None), ('/api/instances', 'GET', None),
                      ('/api/instances', 'POST', {'name': 'unauthorized'}),
                      ('/api/storage', 'GET', None), ('/api/storage', 'POST', {}),
                      ('/api/instances/global/import/settings', 'POST', {}),
                      (rpc, 'POST', {}), ('/frostagent.v1.ModelRouterService/GetState', 'POST', {}),
                      ('/api/security/locked', 'GET', None), ('/api/actionscat/status', 'GET', None)]
        for path, method, payload in management:
            if host_mode:
                assert client(peer, remote_host, 11024, path, payload, method=method)['status'] == 0, path
                assert client(peer, remote_host, 11024, path, payload, FORWARDED, method)['status'] == 0, path
            elif path != '/':
                # Private peers cannot use a spoofed local Host or proxy headers to skip auth.
                assert client(peer, remote_host, 11024, path, payload, method=method)['status'] == 401, path
                assert client(peer, remote_host, 11024, path, payload, FORWARDED, method)['status'] == 401, path
            if not host_mode:
                assert client(peer, remote_host, 11023, path, payload, method=method)['status'] == 404, path
        assert len(api('/api/instances')['instances']) == 1
        for adapter in ('onebot',):
            ws = f'/instances/{instance_id}/ws/{adapter}'
            check_management_websocket(read, ws, token=management_token)
            check_management_websocket(lambda path, headers: read(path, headers={**FORWARDED, **headers}), ws, token=management_token)
            if not host_mode:
                check_management_websocket(published_read, ws, token='synthetic-control-token')
            check_adapter_websocket(lambda path, headers: client(origin, '127.0.0.1', 11023, path, headers=headers), ws)
            if host_mode:
                assert client(peer, remote_host, 11023, ws, headers=UPGRADE)['status'] == 0
                assert client(peer, remote_host, 11023, ws + '?mock=true', headers=UPGRADE)['status'] == 0
            else:
                check_adapter_websocket(lambda path, headers: client(peer, remote_host, 11023, path, headers=headers), ws)
                published = int(command(*compose, 'port', 'frostagent', '11023').rsplit(':', 1)[1])
                assert client(origin, '127.0.0.1', 11023, rpc, {}, UPGRADE)['status'] == 404
                # Verify the host's published adapter port as well as direct bridge traffic.
                check_adapter_websocket(lambda path, headers: published_websocket(published, path, headers), ws)
        # Both protocols have independent inbound credentials on every ingress.
        # The bridge management listener must not inherit anonymous WS behavior.
        for adapter in ('onebot',):
            ws = f'/instances/{instance_id}/ws/{adapter}'
            check_real_websocket_auth(read, ws, required=not host_mode)
            if not host_mode:
                check_real_websocket_auth(published_read, ws, required=True)
                check_real_websocket_auth(lambda path, headers: client(peer, remote_host, 11024, path, headers=headers), ws, required=True)
        updates = [{'key': adapter.upper() + '_WS_INBOUND_TOKEN', 'value': 'synthetic-inbound-' + adapter}
                   for adapter in ('onebot',)]
        update_rpc = f'/instances/{instance_id}/frostagent.v1.SettingsService/UpdateEnvVars'
        assert api(update_rpc, {'updates': updates}, FORWARDED).get('success')
        for adapter in ('onebot',):
            ws = f'/instances/{instance_id}/ws/{adapter}'
            token = 'synthetic-inbound-' + adapter
            check_real_websocket_auth(read, ws, token)
            check_management_websocket(read, ws, token=management_token)
            check_real_websocket_auth(lambda path, headers: client(origin, '127.0.0.1', 11023, path, headers=headers), ws, token)
            if not host_mode:
                check_real_websocket_auth(published_read, ws, token)
                check_real_websocket_auth(lambda path, headers: client(peer, remote_host, 11024, path, headers=headers), ws, token)
                check_real_websocket_auth(lambda path, headers: client(peer, remote_host, 11023, path, headers=headers), ws, token)
                check_real_websocket_auth(lambda path, headers: published_websocket(published, path, headers), ws, token)
                assert published_read(ws + '?mock=true', headers={**UPGRADE, 'Authorization': 'Bearer ' + token})['status'] == 401
                check_management_websocket(published_read, ws, token='synthetic-control-token')
        if not host_mode:
            settings['settings']['WS_LISTEN_ADDR'] = '127.0.0.1:11023'
            assert api('/api/instances/global/import/settings', settings).get('success')
            for adapter in ('onebot',):
                ws = f'/instances/{instance_id}/ws/{adapter}'
                assert client(peer, remote_host, 11023, ws, headers=UPGRADE)['status'] == 0
                check_real_websocket_auth(lambda path, headers: client(peer, remote_host, 11024, path, headers=headers), ws, 'synthetic-inbound-' + adapter)
        assert api(update_rpc, {'clearKeys': [entry['key'] for entry in updates]}, FORWARDED).get('success')
        for adapter in ('onebot',):
            ws = f'/instances/{instance_id}/ws/{adapter}'
            check_adapter_websocket(lambda path, headers: client(origin, '127.0.0.1', 11023, path, headers=headers), ws)
            check_real_websocket_auth(read, ws, required=not host_mode)
            if not host_mode:
                check_real_websocket_auth(lambda path, headers: client(peer, remote_host, 11024, path, headers=headers), ws, required=True)
                assert published_read(ws, headers={**UPGRADE, 'Authorization': 'Bearer synthetic-inbound-' + adapter})['status'] == 401
        print('PASS: inbound adapter tokens, no-token compatibility, management isolation, loopback WS listener')
        if host_mode:
            print('PASS: host topology, double loopback, public Host/Origin, OneBot')
            return

        settings['settings']['WS_LISTEN_ADDR'] = '0.0.0.0:1235'
        assert api('/api/instances/global/import/settings', settings).get('success')
        for address in ('127.0.0.1:1235', '0.0.0.0:1235', '[::]:1235'):
            unsafe = json.loads(json.dumps(settings))
            unsafe['settings']['LISTEN_ADDR'] = address
            unsafe_result = read('/api/instances/global/import/settings', unsafe,
                                 {'Authorization': 'Bearer ' + management_token})
            assert unsafe_result['status'] == 400, (address, unsafe_result)
            assert 'LISTEN_ADDR' not in api('/api/instances/global/backup/settings')['settings']
        for address in ('127.0.0.1:11024', '0.0.0.0:11024'):
            settings['settings']['LISTEN_ADDR'] = address
            assert api('/api/instances/global/import/settings', settings).get('success')
            expected = 0 if address.startswith('127.') else 401
            assert client(peer, remote_host, 11024, '/api/storage')['status'] == expected
        for adapter in ('onebot',):
            ws = f'/instances/{instance_id}/ws/{adapter}'
            check_adapter_websocket(lambda path, headers: client(peer, remote_host, 1235, path, headers=headers), ws)
            published = int(command(*compose, 'port', 'frostagent', '1235').rsplit(':', 1)[1])
            check_adapter_websocket(lambda path, headers: published_websocket(published, path, headers), ws)

        # The legacy local-token flag no longer disables HTTP authentication.
        settings['settings']['MCP_ENFORCE_LOCAL_TOKEN'] = 'true'
        assert api('/api/instances/global/import/settings', settings).get('success')
        assert read('/api/instances', headers=FORWARDED)['status'] == 401
        bearer = {**FORWARDED, 'Authorization': 'Bearer synthetic-control-token'}
        assert read('/api/instances', headers=bearer)['status'] == 200
        for adapter in ('onebot',):
            check_management_websocket(read, f'/instances/{instance_id}/ws/{adapter}', token='synthetic-control-token')
        # The former README bootstrap flow uses these two management endpoints.
        # Test their auth and settings semantics directly rather than executing docs.
        before = api('/api/instances/global/backup/settings', headers=bearer)
        bootstrap_origin = 'https://bootstrap.example.com'
        updated = json.loads(json.dumps(before))
        updated.pop('extra_env', None)
        origins_before = set(filter(None, updated['settings'].get('HTTP_ALLOWED_ORIGINS', '').split(',')))
        updated['settings']['HTTP_ALLOWED_ORIGINS'] = ','.join(sorted(origins_before | {bootstrap_origin}))
        for headers in ({}, {'Authorization': 'Bearer synthetic-incorrect-token'}):
            assert read('/api/instances/global/backup/settings', headers=headers)['status'] == 401
            assert read('/api/instances/global/import/settings', updated, headers=headers)['status'] == 401
            assert api('/api/instances/global/backup/settings', headers=bearer) == before
        assert api('/api/instances/global/import/settings', updated, bearer).get('success')
        after = api('/api/instances/global/backup/settings', headers=bearer)
        origins_after = set(after['settings'].get('HTTP_ALLOWED_ORIGINS', '').split(','))
        assert origins_after == origins_before | {bootstrap_origin}
        before['settings'].pop('HTTP_ALLOWED_ORIGINS', None)
        after['settings'].pop('HTTP_ALLOWED_ORIGINS', None)
        assert after == before, 'origin update changed unrelated settings'
        print('PASS: management endpoint token enforcement and settings preservation')
        settings['settings']['MCP_ENFORCE_LOCAL_TOKEN'] = 'false'
        assert api('/api/instances/global/import/settings', settings, bearer).get('success')
        command(*compose, 'exec', '-T', 'frostagent', 'sh', '-c',
                "printf 'synthetic-sticker-bytes' > /app/data/docker-smoke-marker")
        remove(origin)
        origin = None
        command(*compose, 'stop')
        assert inspect(app)['State']['ExitCode'] == 0
        command(*compose, 'up', '--detach', '--no-build', '--force-recreate')
        app = command(*compose, 'ps', '--quiet', 'frostagent')
        origin = helper(project + '-origin', 'container:' + app)
        wait_ready(read)
        connector_id = command(*compose, 'ps', '--all', '--quiet', 'cloudflared')
        assert inspect(connector_id)['HostConfig']['NetworkMode'] == 'container:' + app
        persisted = api('/api/instances', headers=FORWARDED)['instances']
        assert len(persisted) == 1 and persisted[0]['id'] == instance_id and persisted[0]['enabled'], persisted
        assert command(*compose, 'exec', '-T', 'frostagent', 'cat', '/app/data/docker-smoke-marker') == 'synthetic-sticker-bytes'
        assert client(peer, remote_host, 11024, '/api/storage')['status'] == 401

        # A shared management/adapter port fails before any listener is bound.
        command(*compose, 'stop', 'frostagent')
        database_path = Path(temporary) / 'frostagent.db'
        command('docker', 'cp', app + ':/app/data/frostagent.db', str(database_path))
        with closing(sqlite3.connect(database_path)) as database:
            database.execute("INSERT INTO settings(scope, instance_id, key, value) "
                             "VALUES ('global', '', 'LISTEN_ADDR', '0.0.0.0:1235') "
                             "ON CONFLICT(scope, instance_id, key) DO UPDATE SET value=excluded.value")
            database.commit()
        command('docker', 'cp', str(database_path), app + ':/app/data/frostagent.db')
        volume = config['volumes']['frostagent-data']['name']
        command('docker', 'run', '--rm', '--user', '0', '--entrypoint', 'chown',
                '-v', volume + ':/app/data', IMAGE, '10001:10001', '/app/data/frostagent.db')
        command(*compose, 'start', 'frostagent')
        deadline = time.monotonic() + 15
        while inspect(app)['State']['Status'] != 'exited' and time.monotonic() < deadline:
            time.sleep(0.2)
        assert inspect(app)['State']['ExitCode'] == 1
        logs = subprocess.run(('docker', 'logs', app), capture_output=True, text=True,
                              encoding='utf-8', check=True)
        assert 'management and adapter listeners must use different ports' in logs.stdout + logs.stderr
        assert read('/api/instances')['status'] == 0
        print('PASS: connector namespace, published management token auth, public Host/Origin, API/RPC, '
              'OneBot, SQL guards, non-root, graceful shutdown and persistence')
    except BaseException:
        subprocess.run((*compose, 'logs', '--no-color'), check=False)
        raise
    finally:
        remove(origin)
        remove(peer)
        subprocess.run((*compose, 'down', '--volumes'), check=True)
        if host_mode:
            subprocess.run(('docker', 'network', 'rm', project + '-peer'), check=True)


def main():
    if not __debug__:
        raise RuntimeError('Live smoke requires Python assertions; run without -O or PYTHONOPTIMIZE')
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--host-network', action='store_true',
                        help='also test the Linux Engine host namespace; no Desktop forwarding check')
    args = parser.parse_args()
    root = Path(__file__).resolve().parents[1]
    default = render(root, 'frostagent-config-smoke', 'compose.yaml')
    assert set(default['services']) == {'frostagent'}, 'default deployment added another component'
    assert set(default['volumes']) == {'frostagent-data'}
    assert {(int(port['target']), int(port['published']), port['host_ip'])
            for port in default['services']['frostagent']['ports']} == {
                (11024, 11024, '127.0.0.1'), (11023, 11023, '127.0.0.1')}
    no_token = {key: value for key, value in os.environ.items() if key != 'TUNNEL_TOKEN'}
    missing = subprocess.run(('docker', 'compose', '--env-file', os.devnull,
                              '-f', str(root / 'compose.yaml'), '-f', str(root / 'compose.cloudflare.yaml'),
                              'config', '--quiet'), env=no_token, capture_output=True)
    assert missing.returncode != 0, 'optional connector accepted an empty token'
    command('docker', 'pull', 'python:3.13-alpine')
    command('docker', 'pull', 'cloudflare/cloudflared:latest')
    exercise_image_run()
    with tempfile.TemporaryDirectory(prefix='frostagent-smoke-') as temporary:
        exercise(root, temporary)
        if args.host_network:
            exercise(root, temporary, host_mode=True)
        else:
            print('NOT EXECUTED: opt-in Linux host topology (pass --host-network to include it)')
    print('NOT EXECUTED: live Cloudflare Access authentication, public Tunnel, real IM platforms, '
          'or Docker Desktop host networking')


if __name__ == '__main__':
    main()
