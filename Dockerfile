FROM python:3.12-slim
WORKDIR /app
COPY exporter.py /app/exporter.py
USER 65532:65532
EXPOSE 9806
ENTRYPOINT ["python3", "/app/exporter.py", "--listen", "0.0.0.0"]
