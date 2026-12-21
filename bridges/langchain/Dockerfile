# syntax=docker/dockerfile:1
#
# LangChain bridge image. Listens on :8765 and refuses to start without a
# BRIDGE_SECRET of at least 32 characters. Dependencies are installed from
# requirements-image.txt, locked with hashes.
#
#   docker build -t harness-langchain-bridge bridges/langchain

ARG PY_IMAGE=public.ecr.aws/docker/library/python:3.13-slim@sha256:168d3a5d10f2152f8e8d77b6843ac82c22a846cfefeef7afdf9aa630404e82a7

FROM ${PY_IMAGE} AS build
ENV PIP_DISABLE_PIP_VERSION_CHECK=1 PIP_NO_CACHE_DIR=1
RUN python -m venv /venv
COPY requirements.txt requirements-image.txt /tmp/
RUN /venv/bin/pip install --require-hashes --only-binary=:all: -r /tmp/requirements-image.txt

FROM ${PY_IMAGE}
ARG VERSION=""
LABEL org.opencontainers.image.title="llm-open-harness LangChain bridge" \
      org.opencontainers.image.description="Exposes LangChain chat models to llm-open-harness (provider type langchain)" \
      org.opencontainers.image.source="https://github.com/pcmerc/llm-open-harness" \
      org.opencontainers.image.licenses="GPL-3.0-or-later" \
      org.opencontainers.image.version="${VERSION}"
RUN groupadd -r -g 10001 bridge && useradd -r -u 10001 -g bridge -d /app -s /usr/sbin/nologin bridge
COPY --from=build /venv /venv
COPY server.py /app/
ENV PATH=/venv/bin:$PATH PYTHONDONTWRITEBYTECODE=1 PYTHONUNBUFFERED=1 BRIDGE_STRICT=1
WORKDIR /app
USER 10001:10001
EXPOSE 8765
HEALTHCHECK --interval=30s --timeout=5s --start-period=20s \
  CMD ["python", "-c", "import urllib.request,sys; sys.exit(0 if urllib.request.urlopen('http://127.0.0.1:8765/healthz', timeout=4).status == 200 else 1)"]
ENTRYPOINT ["uvicorn", "server:app", "--host", "0.0.0.0", "--port", "8765", "--no-server-header"]
