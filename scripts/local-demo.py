#!/usr/bin/env python3
"""Run the real development services against the repository's local dependencies.

No production configuration or external provider credentials are used.
"""
import argparse
import base64
from contextlib import contextmanager
import fcntl
import hashlib
import json
import os
from pathlib import Path
import secrets
import shutil
import signal
import subprocess
import time
import urllib.error
import urllib.request
from urllib.parse import unquote, urlsplit

ROOT = Path(__file__).resolve().parent.parent
STATE = ROOT / '.local/client-demo'
SECRETS = STATE / 'secrets'
TENANT = 'afc1e0db-73cf-40b3-9927-33590133da0b'
PORTS = {'platform': 8080, 'gateway': 8082, 'identity': 8083,
         'configuration': 8084, 'catalog': 8085, 'transaction': 8086,
         'media': 8087, 'messaging': 8088, 'notification': 8089,
         'admin': 8090, 'customer-web': 8091, 'support': 8092, 'audit': 8093}


def secret(name):
    return str(SECRETS / name)


def compose(*args):
    executable = shutil.which('docker-compose')
    if executable:
        command = [executable]
    elif shutil.which('docker'):
        command = ['docker', 'compose']
    else:
        raise SystemExit('Install Docker Compose to run the local backend.')
    docker_env = dict(
        os.environ, DOCKER_CONTEXT=os.environ.get('DOCKER_CONTEXT', 'colima-p4u-validation')
    )
    subprocess.run([*command, '-f', 'deploy/local/compose.yaml', *args],
                   cwd=ROOT, env=docker_env, check=True)


def prepare():
    # A paired local installation contains accepted financial authorizations and
    # reviewed binaries. Re-preparing must never rebuild from unrelated WIP or
    # rerun the initial demo fixtures over those records.
    if (STATE / 'state' / 'paired-validation-snapshot').exists():
        raise SystemExit(
            'A validated local installation already exists. Use start or status; '
            'prepare is only for a fresh installation. Apply later reviewed '
            'migrations with the paired rollout procedure in deploy/local/CLIENT_DEMO.md.'
        )
    for directory in (SECRETS, STATE / 'logs', STATE / 'state', STATE / 'bin'):
        directory.mkdir(parents=True, exist_ok=True)
    SECRETS.chmod(0o700)
    for name in ('refresh-hmac', 'guest-hmac', 'booking-otp', 'emergency-data',
                 'local-contact', 'private-read', 'admin-exchange', 'order-notification', 'customer-token'):
        p = SECRETS / name
        if not p.exists():
            p.write_text(secrets.token_hex(16))
        p.chmod(0o600)
    p = SECRETS / 'device-token'
    if not p.exists():
        p.write_text(base64.b64encode(secrets.token_bytes(32)).decode())
    p.chmod(0o600)
    p = SECRETS / 'jwt-private.pem'
    if not p.exists():
        subprocess.run(['openssl', 'genpkey', '-algorithm', 'RSA', '-pkeyopt',
                        'rsa_keygen_bits:2048', '-out', str(p)], check=True, capture_output=True)
    p.chmod(0o600)
    subprocess.run(['openssl', 'pkey', '-in', str(p), '-pubout', '-out', secret('jwt-public.pem')],
                   check=True, capture_output=True)
    values = {'database': 'postgres://planext4u_local:local-only-password@127.0.0.1:54320/planext4u_local?sslmode=disable',
              'redis': 'redis://127.0.0.1:63790/0', 'nats': 'nats://127.0.0.1:42220',
              'scanner': 'local-media-scanner-token', 's3-access': 'planext4u-local',
              's3-secret': 'local-only-object-password'}
    for name in PORTS:
        if name in ('platform', 'gateway'):
            continue
        role = name.replace('-', '_')
        values[name + '.database'] = (f'postgres://planext4u_{role}_login:local-{name}-only'
                                      '@127.0.0.1:54320/planext4u_local?sslmode=disable')
    for name, value in values.items():
        p = SECRETS / name
        p.write_text(value)
        p.chmod(0o600)
    zones = [dict(tenant_id=TENANT, id='chennai-central', country='IN', locality='Chennai',
                  minimum_latitude=12.8, maximum_latitude=13.4,
                  minimum_longitude=80.0, maximum_longitude=80.5,
                  postal_codes=['600001', '600002', '600003'])]
    (STATE / 'zones.json').write_text(json.dumps(zones))
    subprocess.run(['go', 'build', '-o', str(STATE / 'bin') + '/',
                    *['./cmd/' + n for n in PORTS], './cmd/migrate'], cwd=ROOT, check=True)
    compose('up', '--detach', '--build', '--wait')
    subprocess.run([str(STATE / 'bin/migrate'), '-service', 'all'], cwd=ROOT,
                   env=dict(os.environ, MIGRATION_DATABASE_URL_FILE=secret('database')), check=True)
    sql = (ROOT / 'deploy/local/create-service-logins.sql').read_text()
    sql += '\n' + (ROOT / 'deploy/local/seed-transaction.sql').read_text().replace('local-customer-001', 'customer-synthetic-001')
    sql += "\nUPDATE identity.identities SET provider_subject='customer-synthetic-001' WHERE id='2da29782-f277-40ba-a526-d153be421243';\n"
    actors = [('d5c667ab-3019-48f3-be65-bd742fa7bed2', 'vendor-synthetic-001', 'VENDOR', 'P4U Demo Vendor'),
              ('ce3a325d-3914-4d32-99cd-617e508e2171', 'rider-synthetic-001', 'RIDER', 'P4U Demo Rider')]
    for identity, subject, role, label in actors:
        sql += f"""
INSERT INTO identity.identities(id,tenant_id,provider,provider_subject,created_at)
VALUES('{identity}','{TENANT}','local','{subject}',now()) ON CONFLICT(id) DO NOTHING;
INSERT INTO identity.profiles(identity_id,display_name,locale,time_zone,version,updated_at)
VALUES('{identity}','{label}','en','Asia/Kolkata',1,now()) ON CONFLICT(identity_id) DO NOTHING;
INSERT INTO identity.identity_roles(identity_id,role,granted_at)
VALUES('{identity}','{role}',now()) ON CONFLICT DO NOTHING;
"""
    snapshot = dict(tenant_id=TENANT, country='IN', revision=1,
                    published_at=time.strftime('%Y-%m-%dT%H:%M:%SZ', time.gmtime()),
                    minimum_versions={p: '0.0.0' for p in ('IOS', 'ANDROID', 'WEB')},
                    latest_versions={p: '0.1.0' for p in ('IOS', 'ANDROID', 'WEB')},
                    supported_locales=['en', 'ta'], default_locale='en',
                    consent_policies=[dict(purpose='ANALYTICS', policy_version='local-demo-v1', required=False),
                                      dict(purpose='LOCATION_SERVICEABILITY', policy_version='local-demo-v1', required=True)],
                    flags={k: True for k in ('customer_home', 'catalog_read', 'service_booking', 'food_ordering',
                                           'vendor_operations', 'rider_fulfillment', 'order_chat', 'settlements',
                                           'support', 'socio', 'homes', 'classifieds', 'emergency')},
                    home_sections=[dict(id='local-catalog', kind='CATALOG', title_key='home.daily_needs', enabled=True, priority=1)],
                    pages=[])
    document = json.dumps(snapshot).replace("'", "''")
    sql += f"\nINSERT INTO configuration.snapshots(tenant_id,country,revision,document,published_at) VALUES('{TENANT}','IN',1,'{document}'::jsonb,now()) ON CONFLICT(tenant_id,country) DO UPDATE SET document=excluded.document,published_at=now();\n"
    pg_env = dict(os.environ, PGHOST='127.0.0.1', PGPORT='54320', PGUSER='planext4u_local',
                  PGPASSWORD='local-only-password', PGDATABASE='planext4u_local')
    for name in PORTS:
        if name not in ('platform', 'gateway'):
            pg_env['PLANEXT4U_LOCAL_' + name.replace('-', '_').upper() + '_PASSWORD'] = 'local-' + name + '-only'
    with (STATE / 'logs/prepare-seed.log').open('w') as log:
        subprocess.run(['psql', '-X', '-v', 'ON_ERROR_STOP=1'], input=sql, text=True,
                       env=pg_env, stdout=log, stderr=subprocess.STDOUT, check=True)
    # Only synthetic local object-store credentials are used here.
    curl = ['curl', '--silent', '--show-error', '--fail', '--aws-sigv4', 'aws:amz:ap-south-1:s3',
            '--user', 'planext4u-local:local-only-object-password']
    endpoint = 'http://127.0.0.1:9000/p4u-client-demo'
    if subprocess.run(curl + ['--head', endpoint], stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL).returncode:
        subprocess.run(curl + ['-X', 'PUT', endpoint], check=True)
    print('Local development database, synthetic actors, configuration and object bucket prepared.')


def configuration(name):
    saved = STATE / 'state' / 'validated-runtime' / (name + '.json')
    if saved.exists():
        if saved.is_symlink() or saved.stat().st_mode & 0o077:
            raise SystemExit('Validated runtime settings must be private regular files.')
        record = json.loads(saved.read_text())
        binary = STATE / 'bin' / name
        digest = hashlib.sha256(binary.read_bytes()).hexdigest()
        environment = record.get('environment')
        if (record.get('binary_sha256') != digest or
                not isinstance(environment, dict) or
                not all(isinstance(k, str) and isinstance(v, str)
                        for k, v in environment.items()) or
                environment.get('APP_ENV') != 'development' or
                environment.get('HTTP_ADDRESS') != f'127.0.0.1:{PORTS[name]}'):
            raise SystemExit('Validated runtime settings do not match the owned local binary.')
        return dict(environment)
    env = dict(os.environ, APP_ENV='development',
               HTTP_ADDRESS=f'127.0.0.1:{PORTS[name]}',
               DATABASE_MAX_CONNS='5', DATABASE_MIN_CONNS='1',
               LOG_LEVEL='info')
    if name not in ('gateway', 'platform'):
        env['DATABASE_URL_FILE'] = secret(name + '.database')
    if name == 'identity':
        env.update(PROVIDER_BASE_URL='http://127.0.0.1:18081', TENANT_ID=TENANT,
                   ALLOWED_COUNTRIES='IN', JWT_ISSUER='http://identity.local',
                   JWT_AUDIENCE='planext4u-mobile', JWT_KEY_ID='local-client-demo',
                   JWT_PRIVATE_KEY_FILE=secret('jwt-private.pem'),
                   REFRESH_HMAC_KEY_FILE=secret('refresh-hmac'),
                   GUEST_SESSION_HMAC_KEY_FILE=secret('guest-hmac'))
    elif name == 'gateway':
        routes = {'/v1/auth': 8083, '/v1/me': 8083, '/v1/bootstrap': 8084,
                  '/v1/cms': 8084, '/v1/catalog': 8085,
                  '/v1/home': 8085, '/v1/geocoding': 8085,
                  '/v1/serviceability': 8085, '/v1/media': 8087,
                  '/v1/notification': 8089, '/v1/notifications': 8089,
                  '/v1/support': 8092,
                  '/v1/export-sources/identity': 8083,
                  '/v1/export-sources/transaction': 8086,
                  '/v1/export-sources/administration': 8090,
                  '/v1/export-sources/catalog': 8085,
                  '/v1/export-sources/media': 8087,
                  '/v1/export-sources/notification': 8089,
                  '/v1/export-sources/support': 8092}
        env.update(JWT_ISSUER='http://identity.local', JWT_AUDIENCE='planext4u-mobile',
                   JWT_KEY_ID='local-client-demo', JWT_PUBLIC_KEY_FILE=secret('jwt-public.pem'),
                   REDIS_URL_FILE=secret('redis'), UPSTREAM_URL='http://127.0.0.1:8086',
                   UPSTREAM_ROUTES=json.dumps({k: f'http://127.0.0.1:{v}' for k, v in routes.items()}),
                   IP_RATE_LIMIT='1000', PRINCIPAL_RATE_LIMIT='1000', GUEST_RATE_LIMIT='1000')
    elif name == 'catalog':
        env['SERVICEABILITY_ZONES_FILE'] = str(STATE / 'zones.json')
    elif name == 'transaction':
        env.update(TENANT_ID=TENANT, SUPPORTED_COUNTRIES='IN',
                   FULFILLMENT_EXACT_DUTY_REQUIRED='true',
                   BOOKING_OTP_KEY_FILE=secret('booking-otp'),
                   EMERGENCY_DATA_KEY_FILE=secret('emergency-data'),
                   LOCAL_VERTICALS_CONTACT_KEY_FILE=secret('local-contact'),
                   MEDIA_PRIVATE_READ_KEY_FILE=secret('private-read'),
                   MEDIA_BASE_URL='http://127.0.0.1:8087',
                   NOTIFICATION_BASE_URL='http://127.0.0.1:8089',
                   ORDER_NOTIFICATION_HMAC_KEY_FILE=secret('order-notification'))
    elif name == 'media':
        env.update(AWS_REGION='ap-south-1', MEDIA_BUCKET='p4u-client-demo',
                   S3_ENDPOINT='http://127.0.0.1:9000', S3_FORCE_PATH_STYLE='true',
                   S3_ACCESS_KEY_ID_FILE=secret('s3-access'), S3_SECRET_ACCESS_KEY_FILE=secret('s3-secret'),
                   MALWARE_SCANNER_URL='http://127.0.0.1:18081/v1/media/scan',
                   MALWARE_SCANNER_TOKEN_FILE=secret('scanner'),
                   MEDIA_PRIVATE_READ_KEY_FILE=secret('private-read'),
                   MEDIA_FFMPEG_PATH='/opt/homebrew/bin/ffmpeg',
                   MEDIA_FFPROBE_PATH='/opt/homebrew/bin/ffprobe')
    elif name == 'messaging':
        env.update(NATS_URL_FILE=secret('nats'), NATS_BOOTSTRAP_STREAM='true',
                   WORKER_ID='client-demo-local')
    elif name == 'notification':
        env.update(DEVICE_TOKEN_KEY_FILE=secret('device-token'),
                   ORDER_NOTIFICATION_HMAC_KEY_FILE=secret('order-notification'))
    elif name == 'admin':
        env.update(ADMIN_EXCHANGE_SECRET_FILE=secret('admin-exchange'),
                   ADMIN_ALLOWED_ORIGINS='http://localhost:4173,http://127.0.0.1:4173')
    elif name == 'customer-web':
        env.update(CUSTOMER_WEB_ALLOWED_ORIGINS='http://localhost:8091,http://127.0.0.1:8091',
                   IDENTITY_BASE_URL='http://127.0.0.1:8083', PLATFORM_GATEWAY_URL='http://127.0.0.1:8082',
                   GUEST_SESSION_HMAC_KEY_FILE=secret('guest-hmac'),
                   CUSTOMER_WEB_TOKEN_KEY_FILE=secret('customer-token'))
    return env


def ready(name):
    try:
        with urllib.request.urlopen(f'http://127.0.0.1:{PORTS[name]}/readyz', timeout=3) as r:
            return r.status == 200
    except (OSError, urllib.error.HTTPError):
        return False


def pid_path(name):
    return STATE / 'state' / (name + '.pid')


def running_pid(name):
    try:
        pid = int(pid_path(name).read_text())
    except (FileNotFoundError, ValueError):
        return None
    if pid <= 0:
        return None
    process = subprocess.run(
        ['ps', '-p', str(pid), '-o', 'command='], capture_output=True, text=True
    )
    return pid if process.stdout.strip() == str(STATE / 'bin' / name) else None


@contextmanager
def lifecycle_lock():
    directory = STATE / 'state'
    directory.mkdir(parents=True, exist_ok=True)
    with (directory / 'lifecycle.lock').open('a') as lock:
        fcntl.flock(lock.fileno(), fcntl.LOCK_EX)
        yield


def startup_order():
    return [name for name in PORTS if name != 'gateway'] + ['gateway']


def start_service(name):
    if ready(name):
        return True
    log_path = STATE / 'logs' / (name + '.log')
    existing_pid = running_pid(name)
    process = None
    if existing_pid is None:
        binary = STATE / 'bin' / name
        try:
            with log_path.open('ab') as log:
                process = subprocess.Popen([str(binary)], cwd=ROOT, env=configuration(name),
                                           stdout=log, stderr=subprocess.STDOUT,
                                           start_new_session=True)
        except OSError as error:
            print(name, 'could not start:', error, flush=True)
            return False
        pid_path(name).write_text(str(process.pid))

    deadline = time.monotonic() + 20
    while time.monotonic() < deadline:
        if ready(name):
            return True
        if process is not None and process.poll() is not None:
            break
        if existing_pid is not None and running_pid(name) != existing_pid:
            break
        time.sleep(.25)
    print(name, 'NOT READY: see', log_path, flush=True)
    return False


def start():
    with lifecycle_lock():
        if all(ready(name) for name in PORTS):
            return report_status()
        try:
            compose('start', '--wait', '--wait-timeout', '60')
        except subprocess.CalledProcessError:
            print('Local dependencies are unavailable. Check the Docker context and Compose health.',
                  flush=True)
            return False
        (STATE / 'logs').mkdir(parents=True, exist_ok=True)
        started = [start_service(name) for name in startup_order()]
        return report_status() and all(started)


def refresh_delivery_slots():
    # This tool owns demo inventory in the checkout calendar only. Earlier
    # orders and quotes may still reference expired slots.
    dsn = Path(secret('database')).read_text().strip()
    target = urlsplit(dsn)
    if (target.scheme, target.hostname, target.port, target.path, target.username) != (
            'postgres', '127.0.0.1', 54320, '/planext4u_local', 'planext4u_local'):
        raise SystemExit('Expected the local demo database on loopback port 54320.')
    venue = 'Asia/Kolkata'
    sql = """
WITH calendar AS (
    SELECT ((transaction_timestamp() AT TIME ZONE :'venue')::date + days.offset_days)
        + windows.opens AS local_start
    FROM generate_series(0, 3) AS days(offset_days)
    CROSS JOIN (VALUES (TIME '10:00'), (TIME '14:00'), (TIME '18:00')) AS windows(opens)
), upcoming AS (
    SELECT local_start AT TIME ZONE :'venue' AS starts_at, local_start
    FROM calendar
), inserted AS (
    INSERT INTO commerce.delivery_slots
        (id, tenant_id, country, window_start, window_end, fee_minor, currency, capacity, revision)
    SELECT md5(:'tenant' || ':local-demo-slot-v1:' || local_start::text)::uuid,
           :'tenant'::uuid, 'IN', starts_at, starts_at + interval '2 hours',
           2500, 'INR', 100, 1
    FROM upcoming WHERE starts_at > transaction_timestamp()
    ON CONFLICT (id) DO NOTHING
    RETURNING id
)
SELECT count(*) FROM inserted;
"""
    env = dict(os.environ, PGHOST=target.hostname, PGPORT=str(target.port),
               PGDATABASE=target.path[1:], PGUSER=target.username,
               PGPASSWORD=unquote(target.password or ''), PGSSLMODE='disable')
    result = subprocess.run(
        ['psql', '-XAtq', '--set=ON_ERROR_STOP=1', '--set=tenant=' + TENANT,
         '--set=venue=' + venue],
        env=env, input=sql, text=True, check=True, stdout=subprocess.PIPE,
    )
    print(f'Added {int(result.stdout.strip())} future India demo delivery slots.')


def report_status():
    states = {name: ready(name) for name in PORTS}
    for name, healthy in states.items():
        print(name, PORTS[name], 'READY' if healthy else 'NOT READY', flush=True)
    return all(states.values())


def stop():
    with lifecycle_lock():
        stopping = {}
        for name in reversed(startup_order()):
            pid = running_pid(name)
            if pid is not None:
                try:
                    os.kill(pid, signal.SIGTERM)
                except ProcessLookupError:
                    continue
                print(name, 'STOPPING', flush=True)
                stopping[name] = pid
        deadline = time.monotonic() + 20
        while stopping:
            stopping = {name: pid for name, pid in stopping.items() if running_pid(name) == pid}
            if not stopping or time.monotonic() >= deadline:
                break
            time.sleep(.25)
        for name in PORTS:
            if name in stopping:
                print(name, 'STILL RUNNING', flush=True)
            else:
                pid_path(name).unlink(missing_ok=True)
        return not stopping


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('action', choices=('prepare', 'start', 'status', 'stop', 'refresh-delivery-slots'))
    action = parser.parse_args().action
    if action == 'prepare':
        with lifecycle_lock():
            prepare()
    elif action == 'start':
        raise SystemExit(0 if start() else 1)
    elif action == 'stop':
        raise SystemExit(0 if stop() else 1)
    elif action == 'refresh-delivery-slots':
        with lifecycle_lock():
            refresh_delivery_slots()
    else:
        raise SystemExit(0 if report_status() else 1)
