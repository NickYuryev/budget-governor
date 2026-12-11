# Build context is the repo root so the shared providers/ price table comes along.
FROM python:3.12-slim
WORKDIR /app
COPY dashboard/pyproject.toml ./
COPY dashboard/app ./app
COPY dashboard/static ./static
COPY providers ./providers
RUN pip install --no-cache-dir .
EXPOSE 3000
CMD ["python", "-m", "uvicorn", "app.main:app", "--host", "0.0.0.0", "--port", "3000"]
