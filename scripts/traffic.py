#!/usr/bin/env python3
"""Send a fixed, cache-friendly request mix through CPA to every Kedaya lane.

Each lane gets the same long shared prefix (so the upstream can serve it from
cache after the first request) and a short varying question, alternating
streaming and non-streaming, over the protocol a real client of that model
family would use. Prints one line per request: protocol, stream, HTTP status,
and the usage the response reported. Never prints a key.

Env: CPA_URL, CLIENT_KEY, MODEL_PREFIX (kedaya/), ROUNDS (default 6).
Args: model=protocol pairs, protocol one of messages|responses|chat.
"""
import json
import os
import sys
import urllib.error
import urllib.request

PREFIX = " ".join(
    f"Rule {i}: when a reviewer reads line {i} of a change, they check that the name says what the value is, "
    f"that the error path is tested, and that nothing is logged that could hold a secret." for i in range(1, 90)
)


def post(path, body, headers, stream):
    req = urllib.request.Request(os.environ["CPA_URL"] + path, data=json.dumps(body).encode(), method="POST",
                                 headers={"Content-Type": "application/json", **headers})
    try:
        with urllib.request.urlopen(req, timeout=300) as resp:
            raw = resp.read().decode()
            return resp.status, raw
    except urllib.error.HTTPError as e:
        return e.code, e.read().decode()[:300]


def usage_of(raw, stream):
    """The last usage object in a JSON body or an SSE stream."""
    found = None
    chunks = [raw] if not stream else [l[5:].strip() for l in raw.splitlines() if l.startswith("data:")]
    for c in chunks:
        try:
            doc = json.loads(c)
        except ValueError:
            continue
        for cand in (doc.get("usage"), (doc.get("message") or {}).get("usage"), (doc.get("response") or {}).get("usage")):
            if cand:
                found = cand
    return found


def run(model, protocol, rounds):
    global PREFIX
    if os.environ.get("PREFIX_SALT"):
        # A new salt is a new prompt prefix: the first request writes it to cache.
        PREFIX = "Session " + os.environ["PREFIX_SALT"] + ". " + PREFIX
    key = os.environ["CLIENT_KEY"]
    name = os.environ.get("MODEL_PREFIX", "kedaya/") + model
    for i in range(rounds):
        stream = i % 2 == 1
        question = f"In one short sentence, what does rule {7 * i + 3} ask the reviewer to check?"
        if protocol == "messages":
            body = {"model": name, "max_tokens": 60, "stream": stream,
                    "system": [{"type": "text", "text": PREFIX, "cache_control": {"type": "ephemeral"}}],
                    "messages": [{"role": "user", "content": question}]}
            status, raw = post("/v1/messages", body, {"x-api-key": key, "anthropic-version": "2023-06-01"}, stream)
        elif protocol == "responses":
            body = {"model": name, "max_output_tokens": 200, "stream": stream, "instructions": PREFIX, "input": question}
            status, raw = post("/v1/responses", body, {"Authorization": "Bearer " + key}, stream)
        else:
            body = {"model": name, "max_tokens": 60, "stream": stream,
                    "messages": [{"role": "system", "content": PREFIX}, {"role": "user", "content": question}]}
            if stream:
                body["stream_options"] = {"include_usage": True}
            status, raw = post("/v1/chat/completions", body, {"Authorization": "Bearer " + key}, stream)
        u = usage_of(raw, stream)
        print(json.dumps({"model": name, "protocol": protocol, "stream": stream, "status": status,
                          "usage": u, "error": None if status == 200 else raw[:200]}), flush=True)


def main():
    rounds = int(os.environ.get("ROUNDS", "6"))
    for arg in sys.argv[1:]:
        model, protocol = arg.rsplit("=", 1)
        run(model, protocol, rounds)


if __name__ == "__main__":
    main()
