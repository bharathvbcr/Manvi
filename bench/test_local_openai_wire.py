"""Local OpenAI-compatible client (vLLM / LM Studio) wire tests. No network."""
import json
import os
import sys
import urllib.error

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import mh.model as M

from mh.checks import FAIL, PASS, check  # noqa: E402


class _Resp:
    def __init__(self, payload):
        self._payload = (
            payload if isinstance(payload, bytes)
            else json.dumps(payload).encode()
        )

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        return False

    def read(self, n=-1):
        return self._payload


def drive(client, messages, tools=None, responses=None, raiser=None, retries=0):
    bodies = []
    queue = list(responses or [])

    class _Req:
        def __init__(self, url, data=None, headers=None):
            bodies.append(json.loads(data.decode()))
            drive.last_headers = dict(headers or {})
            drive.last_url = url

    def _urlopen(req, timeout=None):
        if raiser is not None:
            raise raiser(len(bodies))
        if not queue:
            raise AssertionError("client sent more requests than queued")
        return _Resp(queue.pop(0))

    real_req, real_open = M.urllib.request.Request, M.urllib.request.urlopen
    M.urllib.request.Request = _Req
    M.urllib.request.urlopen = _urlopen
    result = error = None
    try:
        result = client.chat(messages, tools=tools, retries=retries)
    except Exception as e:
        error = e
    finally:
        M.urllib.request.Request, M.urllib.request.urlopen = real_req, real_open
    return bodies, result, error


TOOLS = [{"type": "function", "function": {
    "name": "run_shell", "description": "run",
    "parameters": {"type": "object", "properties": {"cmd": {"type": "string"}}}}}]

MSGS = [
    {"role": "system", "content": "sys"},
    {"role": "user", "content": "fix it"},
    {"role": "assistant", "content": "checking",
     "tool_calls": [{"id": "call_1", "function": {"name": "run_shell", "arguments": {"cmd": "ls"}}}]},
    {"role": "tool", "name": "run_shell", "tool_call_id": "call_1", "content": "ok"},
]

OK_RESPONSE = {
    "choices": [{"index": 0, "finish_reason": "tool_calls", "message": {
        "role": "assistant", "content": "running tests", "reasoning_content": "step 1",
        "tool_calls": [{"id": "call_2", "type": "function", "function": {
            "name": "run_shell", "arguments": '{"cmd": "pytest -q"}'}}]}}],
    "usage": {"prompt_tokens": 250, "completion_tokens": 45},
}


print("dispatch")
c_vllm = M.Client("qwen2.5-coder:7b", base_url="http://127.0.0.1:8000/v1", runtime="vllm")
check("runtime=vllm dispatches to LocalOpenAIClient",
      isinstance(c_vllm, M.LocalOpenAIClient), type(c_vllm).__name__)
check("vllm url targets /v1/chat/completions",
      c_vllm.url == "http://127.0.0.1:8000/v1/chat/completions", c_vllm.url)

c_lms = M.Client("lmstudio-model", base_url="http://127.0.0.1:1234/v1", runtime="lm-studio")
check("runtime=lm-studio dispatches to LocalOpenAIClient",
      isinstance(c_lms, M.LocalOpenAIClient), type(c_lms).__name__)
check("lm-studio url targets /v1/chat/completions",
      c_lms.url == "http://127.0.0.1:1234/v1/chat/completions", c_lms.url)

c_ollama = M.Client("qwen2.5-coder:7b", base_url="http://127.0.0.1:11434/v1", runtime="ollama")
check("runtime=ollama stays on Ollama Client",
      type(c_ollama) is M.Client, type(c_ollama).__name__)
check("ollama client strips /v1 suffix for /api/chat host",
      c_ollama.host == "http://127.0.0.1:11434", c_ollama.host)

c_default = M.Client("qwen2.5-coder:7b")
check("default local Client stays on Ollama Client",
      type(c_default) is M.Client and c_default.host == M.DEFAULT_HOST,
      f"{type(c_default).__name__} {c_default.host}")


print("request shape and seed pinning")
c = M.LocalOpenAIClient("qwen2.5-coder:7b", base_url="http://127.0.0.1:8000/v1",
                        runtime="vllm", temperature=0.4, top_p=0.9,
                        num_predict=2048, seed=7)
bodies, reply, err = drive(c, MSGS, TOOLS, responses=[OK_RESPONSE])
body = bodies[0] if bodies else {}
check("no error on valid OpenAI response", err is None, str(err))
check("request sent to <base_url>/chat/completions",
      drive.last_url == "http://127.0.0.1:8000/v1/chat/completions", drive.last_url)
check("no Authorization header sent when api_key is unset",
      "Authorization" not in drive.last_headers, str(drive.last_headers))
check("model, temperature, top_p, max_tokens, stream=False sent",
      body.get("model") == "qwen2.5-coder:7b"
      and body.get("temperature") == 0.4
      and body.get("top_p") == 0.9
      and body.get("max_tokens") == 2048
      and body.get("stream") is False, str(body))
check("constructor seed sent", body.get("seed") == 7, str(body.get("seed")))
check("tools and tool_choice=auto sent",
      body.get("tools") == TOOLS and body.get("tool_choice") == "auto")

assistant_msg = next((m for m in body["messages"] if m["role"] == "assistant"), {})
check("assistant tool_call arguments serialized as JSON string",
      isinstance(assistant_msg["tool_calls"][0]["function"]["arguments"], str))

c.options["seed"] = 99
bodies2, _, _ = drive(c, MSGS, responses=[OK_RESPONSE])
check("per-repeat seed updated in client.options reaches the wire",
      bodies2[0].get("seed") == 99, str(bodies2[0].get("seed")))
c.options.pop("seed", None)
bodies3, _, _ = drive(c, MSGS, responses=[OK_RESPONSE])
check("cleared seed is omitted from wire body", "seed" not in bodies3[0])


print("response parsing and error handling")
check("reply content parsed", reply.content == "running tests", repr(reply.content))
check("reply reasoning parsed", reply.reasoning == "step 1", repr(reply.reasoning))
check("reply tool calls coerced to dict args",
      len(reply.tool_calls) == 1
      and reply.tool_calls[0]["name"] == "run_shell"
      and reply.tool_calls[0]["args"] == {"cmd": "pytest -q"},
      str(reply.tool_calls))
check("reply usage and finish_reason parsed",
      reply.prompt_tokens == 250 and reply.output_tokens == 45
      and reply.done_reason == "tool_calls")

_, _, err_empty = drive(c, MSGS, responses=[{"choices": []}])
check("response with no choices raises ModelError",
      isinstance(err_empty, M.ModelError), str(err_empty))

_, _, err_badjson = drive(c, MSGS, responses=[b"not-json"])
check("malformed JSON raises ModelError",
      isinstance(err_badjson, M.ModelError), str(err_badjson))

attempts = []


def _raise_400(n):
    attempts.append(n)
    return urllib.error.HTTPError(
        c.url, 400, "Bad Request", {}, __import__("io").BytesIO(b"bad request"))


_, _, err_400 = drive(c, MSGS, raiser=_raise_400, retries=2)
check("HTTP 400 fails immediately without retrying",
      isinstance(err_400, M.ModelError) and len(attempts) == 1,
      f"attempts={attempts} err={err_400}")


print()
print(f"{len(PASS)} passed, {len(FAIL)} failed")
if FAIL:
    sys.exit(1)
