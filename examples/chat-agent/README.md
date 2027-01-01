# chat-agent

A small agent to try Orch Engine with: about 200 lines of Python, no dependencies. It answers chat requests, lets the model use the agent's tools, and has no security code of its own. What it may do is up to the guards around it.

On Kubernetes, with the operator installed:

```bash
make image-chat-agent image-mcp-echo
bairav model deploy Qwen/Qwen2.5-1.5B-Instruct-GGUF --name qwen --target k8s
bairav skill deploy bairav/mcp-echo:v1 --name notes --target k8s
kubectl create secret generic approvers --from-literal=token="$(openssl rand -hex 32)"
bairav agent deploy bairav/chat-agent:v1 --name helper --target k8s --model qwen --skill notes \
  --tool-approve "notes:save_note" --approver-secret approvers:token

bairav dashboard --control     # then ask it to save a note
```

The note waits until you approve it, next to the chat.

Leave out the model and it only understands `call save_note {"text": "hello"}`, which needs no download and is enough to try tool rules. `SYSTEM_PROMPT` changes its instructions. It speaks MCP over SSE only.
