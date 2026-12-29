package main

const colabRemoteScript = `import base64
import builtins
import gzip
import json
import os
import struct
import sys

MODEL_ID = "deepvk/USER-bge-m3"
MODEL_REVISION = "0cc6cfe48e260fb0474c753087a69369e88709ae"
CACHE_KEY = "_fd_burst_colab_model_state"

os.environ.setdefault("TOKENIZERS_PARALLELISM", "false")

import torch

torch.backends.cuda.matmul.allow_tf32 = False
torch.backends.cudnn.allow_tf32 = False
torch.set_float32_matmul_precision("highest")

try:
    from transformers import AutoConfig, AutoModel, AutoTokenizer
    from transformers.activations import ACT2FN
except ImportError:
    import subprocess
    subprocess.check_call([
        sys.executable, "-m", "pip", "install", "-q",
        "transformers==4.41.2", "sentencepiece",
    ])
    from transformers import AutoConfig, AutoModel, AutoTokenizer
    from transformers.activations import ACT2FN

input_path = os.environ.get("FD_BURST_INPUT", "")
output_path = os.environ.get("FD_BURST_OUTPUT", "")
try:
    batch_size = max(int(os.environ.get("FD_BURST_BATCH_SIZE", "32")), 1)
except ValueError:
    batch_size = 32
if not input_path or not output_path:
    raise SystemExit("FD_BURST_INPUT and FD_BURST_OUTPUT are required")
if not torch.cuda.is_available():
    raise SystemExit("CUDA GPU is unavailable in this Colab session")

state = getattr(builtins, CACHE_KEY, None)
if state is None:
    # Local CPU TEI 1.9.4 Candle warns that it uses GeLU+tanh approximation
    # for this model's hidden_act=gelu. Match that activation so the remote
    # vectors stay inside the 32-canary parity envelope.
    hidden_act = "gelu_pytorch_tanh" if "gelu_pytorch_tanh" in ACT2FN else "gelu_new"
    config = AutoConfig.from_pretrained(MODEL_ID, revision=MODEL_REVISION)
    config.hidden_act = hidden_act
    tokenizer = AutoTokenizer.from_pretrained(MODEL_ID, revision=MODEL_REVISION, use_fast=True)
    model = AutoModel.from_pretrained(
        MODEL_ID,
        revision=MODEL_REVISION,
        config=config,
        torch_dtype=torch.float32,
    )
    device = torch.device("cuda")
    model.to(device)
    model.eval()
    state = (tokenizer, model, device)
    setattr(builtins, CACHE_KEY, state)
else:
    tokenizer, model, device = state

records = []
with gzip.open(input_path, "rt", encoding="utf-8") as src:
    for line in src:
        if line and not line.isspace():
            records.append(json.loads(line))
if not records:
    raise SystemExit("empty FD_BURST_INPUT")

total = len(records)
tmp_output = output_path + ".tmp"
with torch.inference_mode():
    with gzip.open(tmp_output, "wt", encoding="utf-8", compresslevel=6) as dst:
        for start in range(0, total, batch_size):
            chunk = records[start:start + batch_size]
            texts = [rec["text"] for rec in chunk]
            encoded = tokenizer(
                texts,
                padding=True,
                truncation=True,
                max_length=8192,
                return_tensors="pt",
            )
            encoded = {key: value.to(device) for key, value in encoded.items()}
            outputs = model(**encoded)
            pooled = outputs.last_hidden_state[:, 0, :]
            pooled = torch.nn.functional.normalize(pooled.float(), p=2, dim=1)
            cpu_vectors = pooled.detach().to("cpu")
            for rec, vec in zip(chunk, cpu_vectors):
                values = vec.tolist()
                raw = struct.pack(f"<{len(values)}f", *values)
                out_rec = {
                    "type": rec.get("type", "miss"),
                    "digest": rec["digest"],
                    "embedding": base64.b64encode(raw).decode("ascii"),
                }
                dst.write(json.dumps(out_rec, separators=(",", ":")) + "\n")
            print(
                f"[fd-burst-colab] embedded={min(start + batch_size, total)}/{total}",
                flush=True,
            )
os.replace(tmp_output, output_path)
`
