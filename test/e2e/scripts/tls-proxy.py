"""TLS reverse proxy for the E2E test simulator.

Accepts HTTPS on port 8443 using certs mounted at /certs, and forwards
every request to the llm-katan HTTP backend at localhost:8000.  This lets
the main E2E tests run with TLS enabled (the default and only valid mode
when auth.type is non-empty) while keeping llm-katan on plain HTTP.

Runs alongside llm-katan in the same container (see setup-kind.sh).
"""

import http.client
import json
import ssl
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

CERT = "/certs/server.crt"
KEY = "/certs/server.key"
UPSTREAM_HOST = "127.0.0.1"
UPSTREAM_PORT = 8000
LISTEN_PORT = 8443


class ProxyHandler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def do_GET(self):
        self._proxy("GET")

    def do_POST(self):
        self._proxy("POST")

    def do_PUT(self):
        self._proxy("PUT")

    def do_DELETE(self):
        self._proxy("DELETE")

    def _proxy(self, method):
        # Read the incoming body (chunked or content-length)
        body = self._read_body()

        # Forward to llm-katan
        conn = http.client.HTTPConnection(UPSTREAM_HOST, UPSTREAM_PORT, timeout=30)
        headers = {k: v for k, v in self.headers.items()
                   if k.lower() not in ("host", "transfer-encoding")}
        if body:
            headers["content-length"] = str(len(body))
        try:
            conn.request(method, self.path, body=body or None, headers=headers)
            resp = conn.getresponse()
            resp_body = resp.read()
        except Exception as exc:
            self._send_error(502, str(exc))
            return
        finally:
            conn.close()

        # Relay the upstream response
        self.send_response(resp.status)
        for hdr, val in resp.getheaders():
            if hdr.lower() not in ("transfer-encoding", "connection"):
                self.send_header(hdr, val)
        self.send_header("content-length", str(len(resp_body)))
        self.end_headers()
        self.wfile.write(resp_body)

    def _read_body(self):
        if self.headers.get("transfer-encoding", "").lower() == "chunked":
            chunks = []
            while True:
                size = int(self.rfile.readline().split(b";")[0].strip() or b"0", 16)
                if size == 0:
                    while self.rfile.readline() not in (b"\r\n", b"\n", b""):
                        pass
                    break
                chunks.append(self.rfile.read(size))
                self.rfile.readline()
            return b"".join(chunks)
        length = int(self.headers.get("content-length", 0))
        return self.rfile.read(length) if length else b""

    def _send_error(self, status, message):
        out = json.dumps({"error": message}).encode()
        self.send_response(status)
        self.send_header("content-type", "application/json")
        self.send_header("content-length", str(len(out)))
        self.end_headers()
        self.wfile.write(out)

    def log_message(self, fmt, *args):
        pass  # keep container logs quiet


if __name__ == "__main__":
    server = ThreadingHTTPServer(("", LISTEN_PORT), ProxyHandler)
    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    ctx.load_cert_chain(CERT, KEY)
    server.socket = ctx.wrap_socket(server.socket, server_side=True)
    print(f"TLS proxy listening on :{LISTEN_PORT}, forwarding to {UPSTREAM_HOST}:{UPSTREAM_PORT}")
    server.serve_forever()
