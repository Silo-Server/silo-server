# /// script
# requires-python = ">=3.11"
# dependencies = ["huggingface_hub==1.3.0", "numpy==2.4.1", "safetensors==0.7.0"]
# ///
"""Writes src/lib/settingsSearch/wordVectors.bin, the word vectors settings search uses.

    uv run web/scripts/build-settings-search-vectors.py

The source is minishlab/potion-base-2M (MIT), pinned below. The file keeps its Latin
word pieces with each vector rounded to 4 bits per number. wordVectors.ts reads it.

Layout, little-endian: "SWV1", uint32 pieces, uint32 dimensions, uint32 vocabulary
bytes, float32 scale unit; a uint16 scale per piece; two dimensions per byte, low half
first, each stored plus 8; then the vocabulary, one piece per line.
"""

import json
import re
import struct
from pathlib import Path

import numpy as np
from huggingface_hub import hf_hub_download
from safetensors.numpy import load_file

MODEL = "minishlab/potion-base-2M"
REVISION = "389b9f64be5aa4ae7a6bc6fe95ef20ce485ae5da"
OUTPUT = Path(__file__).parent.parent / "src/lib/settingsSearch/wordVectors.bin"

tokenizer = json.loads(Path(hf_hub_download(MODEL, "tokenizer.json", revision=REVISION)).read_text())
vectors = load_file(hf_hub_download(MODEL, "model.safetensors", revision=REVISION))["embeddings"]

kept = sorted(
    (index, piece)
    for piece, index in tokenizer["model"]["vocab"].items()
    if re.fullmatch(r"(##)?[a-z0-9]+", piece)
)
rows = vectors[[index for index, _ in kept]].astype(np.float32)
scales = np.abs(rows).max(axis=1) / 7
unit = float(scales.max()) / 65535
stored_scales = np.maximum(np.round(scales / unit), 1).astype("<u2")
numbers = np.clip(np.round(rows / (stored_scales[:, None] * unit)), -7, 7).astype(np.int8) + 8
packed = (numbers[:, 0::2] | (numbers[:, 1::2] << 4)).astype(np.uint8)
vocabulary = "\n".join(piece for _, piece in kept).encode()

OUTPUT.write_bytes(
    b"SWV1"
    + struct.pack("<IIIf", len(kept), rows.shape[1], len(vocabulary), unit)
    + stored_scales.tobytes()
    + packed.tobytes()
    + vocabulary
)
print(f"{OUTPUT.name}: {len(kept)} pieces, {OUTPUT.stat().st_size} bytes")
