# Copyright 2026 BAIRAV Foundation
# SPDX-License-Identifier: Apache-2.0
#
# bairav/chat-agent: the example agent (server.py). Standard library only.
#   make image-chat-agent

FROM python:3.12-alpine@sha256:b658b05ce9c4eb97ec6fc19424818a1f31993659c2b505a532f470e83807815d

WORKDIR /app
COPY server.py /app/server.py
RUN chmod 0644 /app/server.py && adduser -D -u 1000 bairav
USER 1000:1000

EXPOSE 8000
ENV PORT=8000 PYTHONUNBUFFERED=1
ENTRYPOINT ["python3", "/app/server.py"]
