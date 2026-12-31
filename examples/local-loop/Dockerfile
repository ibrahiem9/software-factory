FROM python:3.12-slim-bookworm
RUN apt-get update && apt-get install -y --no-install-recommends chromium fonts-liberation && rm -rf /var/lib/apt/lists/* \
    && pip install --no-cache-dir 'psycopg[binary]==3.2.9' 'playwright==1.52.0'
ENV HOME=/tmp CHROMIUM_PATH=/usr/bin/chromium PYTHONDONTWRITEBYTECODE=1 PYTHONUNBUFFERED=1
WORKDIR /app
COPY SPEC.md worker.py ./
USER 10001:10001
ENTRYPOINT ["python", "/app/worker.py"]
