# Streamlit demo UI

A thin Python UI over the Go backend's REST gateway. Three demos:

1. **Products** — list/seed products, see live stock.
2. **Place order** — buy, then advance the order through states. Try the
   same advance twice (idempotent no-op) and an illegal transition.
3. **Overselling demo** — fire N concurrent reservations at stock=1, watch
   exactly one succeed.

## Run locally

```bash
# from the project root, with the backend already running (`make run`):
cd web
python -m venv .venv && source .venv/bin/activate
pip install -r requirements.txt
streamlit run app.py
# open http://localhost:8501
```

## Run via docker-compose

`make run` brings up the UI alongside the backend on
[http://localhost:8501](http://localhost:8501).

## Config

| Env var       | Default                  | Meaning                          |
| ------------- | ------------------------ | -------------------------------- |
| `API_BASE`    | `http://localhost:8080`  | REST gateway URL.                |
| `API_TIMEOUT` | `5`                      | Per-request timeout (seconds).   |
