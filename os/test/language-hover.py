#!/usr/bin/env python3
"""Asks a language server one hover the way Nas does (service/code.go) and reports what it cost.

usage: language-hover.py ROOT FILE LINE CHARACTER LANGUAGE_ID EXPECT [--unit UNIT] -- SERVER ARGV...

Prints one line: the wait for the first answer in ms and the server's peak memory in MiB (of the
transient unit when --unit names one, else of the largest process). Exits 1 if the hover's text
lacks EXPECT.
"""
import json
import os
import resource
import subprocess
import sys
import time


def main() -> None:
    split = sys.argv.index("--")
    head, argv = sys.argv[1:split], sys.argv[split + 1:]
    unit = None
    if "--unit" in head:
        at = head.index("--unit")
        unit = head[at + 1]
        del head[at:at + 2]
    root, path, line, character, language, expect = head
    server = subprocess.Popen(argv, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, cwd=root)

    def send(message: dict) -> None:
        raw = json.dumps({"jsonrpc": "2.0", **message}).encode()
        server.stdin.write(b"Content-Length: %d\r\n\r\n" % len(raw) + raw)
        server.stdin.flush()

    def read() -> dict:
        length = 0
        while True:
            header = server.stdout.readline()
            if not header:
                sys.exit(f"language-hover: FAIL: {argv[0]} closed its output")
            header = header.strip()
            if not header:
                break
            name, _, value = header.partition(b":")
            if name.lower() == b"content-length":
                length = int(value)
        return json.loads(server.stdout.read(length))

    def answer(to: int) -> dict:
        while True:
            message = read()
            if "method" in message and "id" in message:
                # The settings Nas gives pyright; nothing for any other request.
                result = None
                if message["method"] == "workspace/configuration":
                    result = [{"pythonPath": "/usr/bin/python3"} if item.get("section") == "python" else None for item in message["params"]["items"]]
                send({"id": message["id"], "result": result})
            elif message.get("id") == to and "method" not in message:
                return message

    uri = "file://" + path
    began = time.monotonic()
    send({"id": 1, "method": "initialize", "params": {
        "processId": None, "rootUri": "file://" + root, "workspaceFolders": [{"uri": "file://" + root, "name": os.path.basename(root)}],
        "capabilities": {"general": {"positionEncodings": ["utf-16"]}, "workspace": {"configuration": True, "workspaceFolders": True},
                         "textDocument": {"hover": {"contentFormat": ["markdown", "plaintext"]}}}}})
    answer(1)
    send({"method": "initialized", "params": {}})
    with open(path, encoding="utf-8") as file:
        send({"method": "textDocument/didOpen", "params": {"textDocument": {"uri": uri, "languageId": language, "version": 1, "text": file.read()}}})
    send({"id": 2, "method": "textDocument/hover", "params": {"textDocument": {"uri": uri}, "position": {"line": int(line), "character": int(character)}}})
    got = answer(2)
    waited = int((time.monotonic() - began) * 1000)
    text = json.dumps(got.get("result") or got.get("error"))
    peak = None
    if unit is not None:
        shown = subprocess.run(["systemctl", "show", unit, "-p", "MemoryPeak", "--value"], capture_output=True, text=True).stdout.strip()
        peak = int(shown) // (1 << 20) if shown.isdigit() else None
    send({"id": 3, "method": "shutdown"})
    answer(3)
    send({"method": "exit"})
    server.stdin.close()
    try:
        server.wait(10)
    except subprocess.TimeoutExpired:
        server.kill()
        server.wait()
    if peak is None:
        peak = resource.getrusage(resource.RUSAGE_CHILDREN).ru_maxrss // 1024
    if expect not in text:
        sys.exit(f"language-hover: FAIL: {language} hover lacks {expect!r}: {text[:400]}")
    print(f"{language}: first hover {waited} ms, peak memory {peak} MiB")


main()
