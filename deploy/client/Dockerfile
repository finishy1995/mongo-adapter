FROM python:3.9-slim
RUN python -m pip install --disable-pip-version-check --no-cache-dir --no-deps pymongo==3.7.2
COPY workload.py /app/workload.py
USER 65532:65532
ENTRYPOINT ["python", "-u", "/app/workload.py"]
