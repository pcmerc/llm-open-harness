# syntax=docker/dockerfile:1
#
# Code-execution image for Chat (chat.code.image): Python with pandas,
# numpy, scipy, matplotlib, openpyxl, xlrd, pyarrow and tabulate, locked
# with hashes in requirements.txt. Like every sandbox it runs with no
# network, a read-only root FS, no capabilities and a non-root user.
#
#   docker build -t harness-sandbox-analysis sandbox/analysis

ARG PY_IMAGE=public.ecr.aws/docker/library/python:3.13-slim@sha256:168d3a5d10f2152f8e8d77b6843ac82c22a846cfefeef7afdf9aa630404e82a7

FROM ${PY_IMAGE} AS build
ENV PIP_DISABLE_PIP_VERSION_CHECK=1 PIP_NO_CACHE_DIR=1
RUN python -m venv /venv
COPY requirements.txt /tmp/
RUN /venv/bin/pip install --require-hashes --only-binary=:all: -r /tmp/requirements.txt

FROM ${PY_IMAGE}
ARG VERSION=""
LABEL org.opencontainers.image.title="llm-open-harness analysis sandbox" \
      org.opencontainers.image.description="Python data-analysis image for code execution in llm-open-harness Chat (chat.code.image)" \
      org.opencontainers.image.source="https://github.com/pcmerc/llm-open-harness" \
      org.opencontainers.image.licenses="GPL-3.0-or-later" \
      org.opencontainers.image.version="${VERSION}"
COPY --from=build /venv /venv
# Matplotlib draws to files only and keeps its font cache in /tmp (the
# root filesystem is read-only in the sandbox).
ENV PATH=/venv/bin:$PATH PYTHONDONTWRITEBYTECODE=1 PYTHONUNBUFFERED=1 \
    MPLBACKEND=Agg MPLCONFIGDIR=/tmp/matplotlib
WORKDIR /workspace
USER 65534:65534
