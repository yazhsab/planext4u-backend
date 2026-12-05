"""Private, authenticated storage scanner and processor for the staging host.

Run behind the internal TLS proxy. ClamAV failures reject processing; no scan
result is inferred from an unavailable engine. Credentials are read from files.
"""
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
import hashlib
import hmac
import io
import json
import math
import os
import re
import socket
import struct
import subprocess
import tempfile

import boto3
from PIL import Image, ImageFilter

ROOT = Path(os.environ['PRIVATE_MEDIA_SECRET_DIRECTORY'])
TOKEN = (ROOT / 'scanner').read_text().strip()
PROCESS_TOKEN = (ROOT / 'processor').read_text().strip()
BUCKET = os.environ['MEDIA_BUCKET']
LIMIT = 100 << 20
Image.MAX_IMAGE_PIXELS = 20_000_000
STORE = boto3.client('s3', endpoint_url=os.environ['S3_ENDPOINT'],
                     region_name='ap-south-1',
                     aws_access_key_id=(ROOT / 's3-access').read_text().strip(),
                     aws_secret_access_key=(ROOT / 's3-secret').read_text().strip())


def scan(payload):
    with socket.create_connection(('127.0.0.1', 33310), timeout=8) as engine:
        engine.settimeout(20)
        engine.sendall(b'zINSTREAM\0')
        for index in range(0, len(payload), 65536):
            chunk = payload[index:index + 65536]
            engine.sendall(struct.pack('!I', len(chunk)) + chunk)
        engine.sendall(b'\0\0\0\0')
        result = b''
        while b'\0' not in result and len(result) < 4096:
            chunk = engine.recv(4096)
            if not chunk:
                break
            result += chunk
    if result == b'stream: OK\0':
        return {'clean': True, 'reason_code': ''}
    if result.endswith(b' FOUND\0'):
        return {'clean': False, 'reason_code': 'MALWARE_DETECTED'}
    raise ValueError('Scan did not complete')


def object_bytes(key):
    if not isinstance(key, str) or not re.fullmatch(r'[A-Za-z0-9_./-]{1,1024}', key) or '..' in key:
        raise ValueError('Invalid object key')
    value = STORE.get_object(Bucket=BUCKET, Key=key)
    try:
        if value['ContentLength'] < 1 or value['ContentLength'] > LIMIT:
            raise ValueError('Invalid object size')
        payload = value['Body'].read(LIMIT + 1)
        if not payload or len(payload) > LIMIT:
            raise ValueError('Invalid object size')
        return value, payload
    finally:
        value['Body'].close()


def process(key, purpose):
    source, payload = object_bytes(key)
    # Retries acknowledge only this worker's durable processing metadata.
    digest = hashlib.sha256(payload).hexdigest()
    if source.get('Metadata', {}).get('p4u-processed-purpose') == purpose and source['Metadata'].get('sha256') == digest:
        return
    if not scan(payload)['clean']:
        raise ValueError('Unsafe upload')
    if purpose in ('DELIVERY_PHOTO', 'SERVICE_COMPLETION'):
        if len(payload) > 15 << 20:
            raise ValueError('Image is too large')
        with Image.open(io.BytesIO(payload)) as image:
            if image.format not in ('JPEG', 'PNG', 'WEBP') or max(image.size) > 4096 or image.width * image.height > 20_000_000:
                raise ValueError('Unsupported image')
            image.load()
            output = io.BytesIO()
            sanitized = image.convert('RGB')
            if purpose == 'DELIVERY_PHOTO':
                # The complete evidence image is privacy blurred; no model is
                # allowed to infer that every face or address was detected.
                sanitized = sanitized.filter(ImageFilter.GaussianBlur(
                    radius=max(3, max(image.size) / 100)))
            sanitized.save(output, format='JPEG', quality=85)
            result, kind = output.getvalue(), 'image/jpeg'
    elif purpose == 'SOCIAL_VOICE':
        if len(payload) > 10 << 20:
            raise ValueError('Audio is too large')
        with tempfile.TemporaryDirectory(prefix='p4u-voice-') as temporary:
            original, target = Path(temporary) / 'source', Path(temporary) / 'processed.m4a'
            original.write_bytes(payload)
            probe = subprocess.run(['/usr/bin/ffprobe', '-v', 'error', '-show_entries',
                                    'format=duration:stream=codec_type', '-of', 'json', str(original)],
                                   capture_output=True, timeout=10, check=False)
            if probe.returncode:
                raise ValueError('Audio inspection failed')
            details = json.loads(probe.stdout)
            duration = float(details.get('format', {}).get('duration', 'nan'))
            if not math.isfinite(duration) or not 0 < duration <= 120 or not any(
                    stream.get('codec_type') == 'audio' for stream in details.get('streams', [])):
                raise ValueError('Unsupported audio duration')
            completed = subprocess.run(['/usr/bin/ffmpeg', '-nostdin', '-v', 'error', '-i', str(original),
                                        '-map', '0:a:0', '-vn', '-map_metadata', '-1',
                                        '-c:a', 'aac', '-b:a', '96k', '-movflags', '+faststart', str(target)],
                                       capture_output=True, timeout=30, check=False)
            if completed.returncode or not target.is_file() or target.stat().st_size > 10 << 20:
                raise ValueError('Audio processing failed')
            result, kind = target.read_bytes(), 'audio/mp4'
    else:
        raise ValueError('Unsupported purpose')
    if not result or not scan(result)['clean']:
        raise ValueError('Processed media scan failed')
    # Protect a concurrently changed source with its current ETag.
    STORE.put_object(Bucket=BUCKET, Key=key, Body=result, ContentType=kind,
                     IfMatch=source['ETag'], CacheControl='private, no-store',
                     Metadata={'sha256': hashlib.sha256(result).hexdigest(), 'p4u-processed-purpose': purpose})


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass  # Object keys and tokens must not reach access logs.

    def reply(self, status, value):
        payload = json.dumps(value).encode()
        self.send_response(status)
        self.send_header('Content-Type', 'application/json')
        self.send_header('Content-Length', str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)

    def do_POST(self):
        if self.path not in ('/scan', '/process'):
            return self.reply(404, {'error': 'not_found'})
        expected = TOKEN if self.path == '/scan' else PROCESS_TOKEN
        if not hmac.compare_digest(self.headers.get('Authorization', ''), 'Bearer ' + expected):
            return self.reply(401, {'error': 'unauthorized'})
        try:
            self.connection.settimeout(30)
            length = int(self.headers.get('Content-Length', '0'))
            if not 0 < length <= LIMIT:
                return self.reply(413, {'error': 'invalid_size'})
            payload = self.rfile.read(length)
            if len(payload) != length:
                raise ValueError('Incomplete body')
            if self.path == '/scan' and self.headers.get('Content-Type') == 'application/octet-stream':
                return self.reply(200, scan(payload))
            value = json.loads(payload)
            if not isinstance(value, dict) or set(value) != ({'object_key'} if self.path == '/scan' else {'object_key', 'purpose'}):
                raise ValueError('Invalid input')
            if self.path == '/scan':
                _, payload = object_bytes(value['object_key'])
                return self.reply(200, scan(payload))
            process(value['object_key'], value['purpose'])
            return self.reply(200, {'processed': True, 'purpose': value['purpose']})
        except Exception:
            return self.reply(503, {'error': 'processing_unavailable'})


if __name__ == '__main__':
    ThreadingHTTPServer(('127.0.0.1', 38095), Handler).serve_forever()
