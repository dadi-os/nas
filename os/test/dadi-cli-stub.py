"""Stub of the Nas endpoints `dadi` calls; records every request body in a log file.

usage: dadi-cli-stub.py PORT LOG [SOCKET]: SOCKET also serves the stub on a unix socket, as Nas's admin
socket, and a GET /access there answers with the user "via-socket"; the port refuses the account routes
but first setup, as Nas does for a caller on the box, when the log's name ends in ".box".
"""
import json
import socketserver
import sys
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer

log_path = sys.argv[2]
state = {
    "dwar": {"ANTHROPIC_API_KEY": "sk-ant-abcdef123456", "GEMINI_API_KEY": "", "OPENAI_API_KEY": "", "DEEPGRAM_API_KEY": ""},
    "chaavi": {"CHAAVI_EMAIL": "me@example.com", "CHAAVI_PASSWORD": ""},
}


box_only = log_path.endswith(".box")


class Handler(BaseHTTPRequestHandler):
    on_socket = False

    def reply(self, status, body):
        data = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    def body(self):
        length = int(self.headers.get("Content-Length", 0))
        raw = self.rfile.read(length).decode()
        with open(log_path, "a") as f:
            f.write(f"{self.command} {self.path} {raw}\n")
        return json.loads(raw) if raw else {}

    def do_GET(self):
        if self.path == "/access" and box_only and not self.on_socket:
            self.reply(403, {"error": {"type": "forbidden", "message": "this route is for the owner's devices"}})
        elif self.path == "/access":
            name = "via-socket" if self.on_socket else "ankur"
            self.reply(200, {"users": [{"name": name, "password_set": True}], "tpm": {"present": True, "enrolled": True, "pcrs": "7"}})
        elif self.path == "/clients":
            self.reply(200, {"clients": [{"node_name": "mac", "online": True, "pending": False, "ip_addresses": ["100.64.0.8"]}, {"node_name": "phone", "online": False, "pending": True, "ip_addresses": []}]})
        elif self.path.startswith("/modules/") and self.path.endswith("/settings"):
            self.reply(200, {"env": state[self.path.split("/")[2]]})
        else:
            self.reply(404, {"error": {"type": "not_found", "message": "no route"}})

    def do_POST(self):
        payload = self.body()
        if self.path == "/access/users":
            self.reply(200, {"username": payload["username"], "created": payload["username"] != "ankur"})
        elif self.path == "/provision":
            if payload["node_name"] == "taken":
                self.reply(409, {"error": {"type": "conflict", "message": "node name taken"}})
            else:
                self.reply(200, {"bundle": "BUNDLE-" + payload["node_name"]})
        else:
            self.reply(404, {"error": {"type": "not_found", "message": "no route"}})

    def do_PUT(self):
        payload = self.body()
        state[self.path.split("/")[2]] = payload["env"]
        self.reply(200, {"ok": True})

    def do_DELETE(self):
        self.body()
        self.reply(200, {"ok": True})

    def log_message(self, *args):
        pass


class SocketHandler(Handler):
    on_socket = True

    def address_string(self):
        return "socket"


class SocketServer(socketserver.UnixStreamServer):
    def get_request(self):
        request, _ = super().get_request()
        return request, ("socket", 0)


if len(sys.argv) > 3:
    threading.Thread(target=SocketServer(sys.argv[3], SocketHandler).serve_forever, daemon=True).start()
HTTPServer(("127.0.0.1", int(sys.argv[1])), Handler).serve_forever()
