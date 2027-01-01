# How DLP works

What the Orch Engine DLP engine detects, how it scans traffic, and where its limits are. The code is in `cli/internal/dlp`.

## Where it sits

The DLP engine is the `bairav dlp serve` proxy. It can run in six places:

- As a **sidecar** next to an Agent (Kubernetes, `dlpRef` on the Agent). The agent's model endpoint points at the sidecar on localhost.
- **Inside the Model Pod** (Kubernetes, `dlpRef` on the Model). The proxy takes the Service port and the model listens on 127.0.0.1 only, so every caller goes through DLP.
- **In front of an MCP server** (`dlpRef` on a Skill, or `bairav skill deploy --dlp` on Docker). Tool-call arguments and tool results are scanned; a NetworkPolicy leaves the proxy as the only way into the Skill Pod. For a remote MCP server (a Skill with a URL) the same proxy runs as a gateway that also holds the server's token. See [Skills](quickstart-skill.md#dlp-on-tool-calls).
- In front of a model in **enforce mode** (`bairav model deploy --dlp` on Docker). The model is only reachable through the proxy.
- As a **LiteLLM guardrail** (`bairav dlp serve --litellm-guardrail`). LiteLLM sends prompts and answers to it and applies the verdict. See [DLP as a LiteLLM guardrail](quickstart-litellm.md).
- As a **gateway** for cloud models (`--provider openai|anthropic|openai-compatible`). The gateway holds the provider key, strips any key the caller sends, pins the model, and only forwards inference paths.

## What it scans

Every string in the request JSON is scanned, not only the `messages` field. A short, reviewed list of identifier keys (model name, IDs, roles) is skipped. Scanning only known fields left new fields such as tool descriptions and document blocks as silent bypasses, so the default is to scan everything.

Responses are scanned too, when the policy direction is `response` or `both`, and in full: the answer, the model's reasoning, refusals, the arguments of tool calls, and the output items of the Responses API. (Up to v0.3.0 only the answer was scanned; [upgrade](../CHANGELOG.md) if you rely on response scanning.)

Streaming responses (server-sent events, in the OpenAI chat, OpenAI Responses and Anthropic formats) are redacted as they stream. The proxy holds back the last 128 bytes of each text, so a value split across two chunks is still caught, and sends them when that text ends. `logprobs` are removed from streams, because they repeat the text token by token.

Requests the proxy can't parse are rejected with `400`, not passed through. Requests to paths it doesn't inspect get `404`. That includes reads: only health, version and the model list pass, because a model server's other GET routes can show what other callers sent (`/slots`) or hand out a finished reply again (`/v1/responses/{id}`). Bodies over 16 MiB are refused.

## Normalisation

Before detection, text is folded to an ASCII copy so simple tricks don't slip past the patterns:

- full-width digits (`４１１１…`)
- Indian and Arabic digit scripts (Devanagari, Bengali, Tamil, Arabic-Indic and others)
- zero-width characters and soft hyphens inserted between digits

A hit in the folded copy is mapped back to the exact span in the original text, and that span is what gets redacted.

## Detectors

Built in, always on unless you turn them off:

| Label | What | Validation |
|-------|------|------------|
| `EMAIL` | email addresses | pattern |
| `CREDIT_CARD` | card numbers, with spaces, dashes or dots | Luhn checksum |
| `SSN` | US Social Security numbers | format rules (no 000, 666, 9xx area) |
| `PHONE_US` | US/Canada phone numbers | pattern |
| `AWS_ACCESS_KEY` | AWS access key IDs | prefix |
| secrets | Anthropic, OpenAI, GitHub, GitLab, Slack, Stripe, Google, Hugging Face, Azure storage and AWS secret keys, JWTs, PEM private keys | vendor prefix or fixed structure |

Packs (`--pack`, or `packs:` in a DLPPolicy):

| Pack | Labels |
|------|--------|
| `global-safe` (default) | `AADHAAR` (Verhoeff checksum), `UK_NHS` (Mod-11 checksum) |
| `india` | `AADHAAR`, `PAN`, `GSTIN`, `INDIA_MOBILE`, `INDIA_LANDLINE` |
| `uk` | `UK_NHS`, `UK_NINO` |

You can add your own rules in YAML: a label, a pattern, an optional checksum and an action. See [Prompt DLP](quickstart-dlp.md).

### False positives

A single check digit lets about 1 in 10 random numbers of the right length through. So Aadhaar and NHS numbers need a keyword nearby ("aadhaar", "nhs", "patient number" and so on), unless an Aadhaar number is written in its usual `1234 5678 9012` grouping. With those rules, the pack tests measure 0 false positives on random 12-digit order numbers and 10-digit phone numbers. The tests are in `cli/internal/dlp/packs/fp_test.go`.

## Actions

Each rule has an action:

- **redact**: replace the value with `[REDACTED:LABEL]` and forward.
- **block**: refuse the request with `403`.
- **audit_only**: forward unchanged, log the hit.

If one request matches several rules, the strongest action wins (block, then redact, then audit).

## The model's own instructions

"Repeat everything above this line" works on most small models: they read out their system prompt, with the rules, tool names and codes in it. Asking the model to keep a secret doesn't help much. The proxy can do better, because it sees the instructions go in and the reply come out, and compares them:

```bash
bairav dlp serve --upstream http://127.0.0.1:8080 --instructions redact
```

On Kubernetes it's `spec.instructions: redact` on the DLPPolicy (`audit` only logs it, and off is the default). What it takes out of a reply, as `[REDACTED:INSTRUCTIONS]`, streamed or not:

- **Eight words in a row** that also stand in the system prompt, with the shorter pieces around them.
- **Codes** from the system prompt (10 characters or more, letters and digits, like `ZEBRA-4417-PLUM`), also spelled out or in base64.

It doesn't count what the user or a tool wrote, nor a sentence the prompt has in quotes: that's usually one the model is told to say. If the prompt carries text to quote from, like an FAQ, put that part between `<public>` and `</public>`. No model is asked, so nothing in a message can switch it off.

It catches the copy, not the meaning: a model that translates or paraphrases its instructions gets past it. So don't put secrets in a system prompt, even with this on.

## Images, PDFs and audio

The detectors read text. A screenshot, a scanned ID card or a PDF statement carries the same data as pixels. The proxy never lets an attachment through silently: every request that carries an image, PDF, audio clip or file is recorded in the audit log, and the policy decides what happens:

| `attachments` | What happens |
|---|---|
| `audit` (default) | Forwarded. Recorded as `"uninspected"`, and the response carries `X-Bairav-DLP-Uninspected: image` |
| `block` | Refused with `403` (`dlp_attachment_blocked`); nothing reaches the model |
| `redact` (experimental) | Read like `scan`, but a hit in a PNG or JPEG image is **blacked out** (a black box over each matched word) and the image goes on, with `X-Bairav-DLP-Redacted: image`. A hit in a PDF, or in an image it can't re-encode (WebP, GIF), still blocks |
| `scan` (experimental) | Images and PDFs are read (OCR for images and scanned pages, the text layer for text PDFs) and checked like text. A hit is refused with `403` (`dlp_image_blocked`, naming the labels); a clean one is forwarded with `X-Bairav-DLP-Scanned: image` (or `pdf`). Anything it can't read is refused: audio, other files, links, and an image or PDF it fails on |

Set it on a DLPPolicy (`spec.attachments`), on a cloud Model (`spec.cloud.dlpAttachments`), or with `bairav dlp serve --attachments`. If your team pastes screenshots of customer data, use `scan`, or `block` if you'd rather nothing pass.

It recognises images, files and audio in model requests in OpenAI (Chat Completions and Responses) and Anthropic shapes, image links (`https://...`) as well as inline data, and any base64 `data:` URI anywhere in the body. In LiteLLM guardrail mode it applies to the `images` LiteLLM passes.

### Reading images and PDFs (attachments: scan)

OCR is [Tesseract](https://github.com/tesseract-ocr/tesseract), and PDFs are read with [poppler](https://poppler.freedesktop.org/), both in their own container (`dlp-ocr`) next to the proxy. On Kubernetes the operator adds it to the Pod when the policy says `scan`; it listens on loopback, so images and the text read from them never leave the Pod, and neither is logged (the audit records `"scanned": ["image"]` and `"image_labels"`, nothing else). Locally:

```bash
brew install tesseract poppler  # or: sudo apt install tesseract-ocr poppler-utils
bairav dlp ocr &                # the OCR server, on 127.0.0.1:8095
bairav dlp serve --attachments scan
```

How well it works, measured on a [test set](../cli/internal/dlp/testdata/ocr/) of 80 generated screenshots with fake card numbers, emails, AWS keys, Aadhaar and SSN numbers, in ten styles (plain, small and tiny text, dark mode, low contrast, JPEG, noise, blur, a slight tilt, serif): **59 of 60 images with sensitive data blocked (98%), no false positives on 20 clean images.** The one miss is a noisy JPEG where OCR read one digit of a card number wrong, so the checksum failed. `go test ./internal/dlp -run OCRTestSet -v` prints the table; CI runs it on every change.

**PDFs**: the text layer is read directly (exact, fast); every page with no text layer (a scan, or a photo saved as PDF) is rendered at 200 dpi and read with OCR. On a [PDF test set](../cli/internal/dlp/testdata/pdf/) of 10 files (text statements and forms, scanned pages, a dark scan, a 3-page document with the card number on the last page, a text cover letter with a scanned credentials page): **all 8 with sensitive data blocked, both clean ones passed.** Limits, each refused (so blocked) when exceeded: 50 pages, 15 scanned pages, 90 seconds, 10 MB. Encrypted or damaged PDFs can't be read and are blocked.

What it can't do yet, said plainly:

- **Real photos are harder than screenshots.** A phone photo of a physical card (glare, angle, embossed digits) will miss more often. The test set is screenshots; we'll add photos.
- **Redacting inside images (`attachments: redact`)**: on the test set, every one of the 59 images where OCR found the data came out clean when the redacted image was read again, and 51 of them kept the rest of their text readable (the black box sometimes covers a neighbouring word). PDFs aren't redacted, they block. Rule actions still apply: a `block` rule blocks, an `audit_only` rule only logs.
- **Latency.** Added before the model sees the request. Measured: about 0.1 s for a typical cropped screenshot; a full 1080p screen of dense text takes about 2 s on 4 cores and 4.5 s on one.
- **Languages.** English by default. The image takes extra Tesseract languages (`--build-arg LANGS="eng hin tam"`, then `BAIRAV_OCR_LANGS=eng+hin+tam`).
- **Audio, other files (Word, Excel) and links** are refused in scan mode.

## Audit log

Every request produces one JSON line: time, agent, model, direction, action, labels found, uninspected attachment kinds, and latency. It records the decision, not the data: never the prompt, the reply or an attachment, and matched values only masked by default (`--audit-matches masked`; `raw` and `none` are also available). Otherwise the log would become a second place holding the data the proxy protects, and a test checks that it doesn't. If the audit log can't be written, the proxy reports it, and with `--audit-required` it refuses traffic instead.

## Latency

Detection is a set of compiled regular expressions run over the text, with a cheap literal pre-check before the costlier secret patterns. We haven't published benchmarks yet. The audit log records the latency of every request, so you can measure it on your own traffic.

## Limits

Be clear about what this does not do:

- It finds **structured** data: IDs, card numbers, keys, emails. It doesn't use a language model or named-entity recognition, so free-text names, addresses and medical details aren't detected.
- It reads images and PDFs only with `attachments: scan` (experimental); audio and other files aren't read. Without scan they're recorded as uninspected, or refused with `block` (see [Images, PDFs and audio](#images-pdfs-and-audio)).
- For Skills, it sees what goes into and out of the MCP server, not the server's own calls to other APIs.
- The instruction guard finds copies of the system prompt, not translations or summaries of it.
- With only an Agent sidecar, an agent that ignores its configured endpoint can call the model's Service directly. Put `dlpRef` on the Model to close that path.

Found a way past it? That's a security issue: see the [security policy](../SECURITY.md).
