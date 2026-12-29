FROM python:3.13.18-slim
COPY --from=ghcr.io/astral-sh/uv:0.14.0 /uv /bin/uv
WORKDIR /work
COPY pyproject.toml uv.lock ./
RUN uv sync --frozen --no-cache
COPY agent.py ./
# what a killed and restarted runtime resumes from lives under /state
RUN useradd --no-create-home agent && mkdir -p /state/home && chown -R agent /state
USER agent
ENV HOME=/state/home PATH=/work/.venv/bin:/usr/local/bin:/usr/bin:/bin PYTHONUNBUFFERED=1
ENTRYPOINT ["python", "agent.py"]
