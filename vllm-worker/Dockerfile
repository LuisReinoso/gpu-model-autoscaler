FROM python:3.12-slim
WORKDIR /app
RUN pip install --no-cache-dir "fastapi==0.115.*" "uvicorn==0.34.*" "prometheus-client==0.21.*"
COPY worker.py .
EXPOSE 8000
CMD ["python", "worker.py"]
