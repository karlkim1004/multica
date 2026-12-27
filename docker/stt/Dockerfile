FROM python:3.12-slim
# av<17: faster-whisper 1.2.1 cannot decode with PyAV 17+.
RUN pip install --no-cache-dir faster-whisper==1.2.1 "av<17"
ARG STT_MODEL=small
ENV STT_MODEL=$STT_MODEL HF_HOME=/models
# Bake the model into the image so it starts without network access.
RUN python -c "from faster_whisper import WhisperModel; WhisperModel('$STT_MODEL', device='cpu', compute_type='int8')"
RUN chmod -R a+rX /models
ENV HF_HUB_OFFLINE=1
COPY server.py /app/server.py
USER nobody
EXPOSE 8000
CMD ["python", "/app/server.py"]
