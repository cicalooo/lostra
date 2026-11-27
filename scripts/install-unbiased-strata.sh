#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
ENGINE_ROOT="${ROOT_DIR}/engine"
SRC_DIR="${ENGINE_ROOT}/UnbiasedStrata"
BIN_DIR="${ENGINE_ROOT}/bin"
LIB_DIR="${ENGINE_ROOT}/lib"
DATA_DIR="${ENGINE_ROOT}/data"
MODEL_DIR="${MODEL_DIR:-}"
LOCAL_BIN="${HOME}/.local/bin"

mkdir -p "${ENGINE_ROOT}" "${BIN_DIR}" "${LIB_DIR}" "${DATA_DIR}" "${LOCAL_BIN}"

echo "[1/5] Preparing cleanroom UnbiasedStrata source in ${SRC_DIR}"
if [ ! -d "${SRC_DIR}/.git" ]; then
  rm -rf "${SRC_DIR}"
  git clone --depth 1 --recurse-submodules --shallow-submodules https://github.com/robertkarl/UnbiasedStrata.git "${SRC_DIR}"
else
  git -C "${SRC_DIR}" fetch --depth 1 origin main || true
  git -C "${SRC_DIR}" submodule update --init --recursive --depth 1
fi

echo "[2/5] Building & testing unbiased-strata HTTP frontend (local C++ toolchain)"
make -C "${SRC_DIR}" frontend -j"$(nproc)"
make -C "${SRC_DIR}" test
FE_BIN=""
for cand in "${SRC_DIR}/build-frontend/bin/unbiased-strata" "${SRC_DIR}/build/bin/unbiased-strata"; do
  if [ -x "${cand}" ]; then
    FE_BIN="${cand}"
    break
  fi
done
if [ -z "${FE_BIN}" ]; then
  echo "ERROR: unbiased-strata binary not found after build" >&2
  exit 1
fi
cp -f "${FE_BIN}" "${BIN_DIR}/unbiased-strata"
chmod +x "${BIN_DIR}/unbiased-strata"

echo "[3/5] Installing CUDA shared runtime & strata engine binaries into ${ENGINE_ROOT}"
find_cuda_lib_dir() {
  for cand in \
    "${LIB_DIR}" \
    /usr/lib/x86_64-linux-gnu \
    /opt/cuda/lib64 \
    "${HOME}/.local/share/strata/components/engine/"*; do
    if [ -f "${cand}/libcudart.so.13" ] && [ -f "${cand}/libcublas.so.13" ]; then
      echo "${cand}"
      return 0
    fi
  done
  return 1
}

CUDA_SRC_DIR="$(find_cuda_lib_dir || true)"
if [ -n "${CUDA_SRC_DIR}" ] && [ "${CUDA_SRC_DIR}" != "${LIB_DIR}" ]; then
  for so in libcudart.so.13 libcublas.so.13 libcublasLt.so.13; do
    if [ -f "${CUDA_SRC_DIR}/${so}" ]; then
      cp -fL "${CUDA_SRC_DIR}/${so}" "${LIB_DIR}/${so}"
    fi
  done
fi

if command -v nvcc >/dev/null 2>&1 || [ -x /opt/cuda/bin/nvcc ]; then
  echo "  -> nvcc detected; compiling full CUDA strata & strata-ik2 engines from cleanroom source"
  NVCC_BIN="$(command -v nvcc || echo /opt/cuda/bin/nvcc)"
  DETECTED_CUDA_ARCHS="${CUDA_ARCHS:-}"
  if [ -z "${DETECTED_CUDA_ARCHS}" ] && command -v nvidia-smi >/dev/null 2>&1; then
    DETECTED_CUDA_ARCHS="$(nvidia-smi --query-gpu=compute_cap --format=csv,noheader 2>/dev/null | head -n1 | tr -d ' .' || true)"
  fi
  PATH="$(dirname "${NVCC_BIN}"):${PATH}" make -C "${SRC_DIR}" -j"$(nproc)"
  if [ -n "${DETECTED_CUDA_ARCHS}" ]; then
    PATH="$(dirname "${NVCC_BIN}"):${PATH}" make -C "${SRC_DIR}" inkling CUDA_ARCHS="${DETECTED_CUDA_ARCHS}"
  else
    PATH="$(dirname "${NVCC_BIN}"):${PATH}" make -C "${SRC_DIR}" inkling
  fi
  cp -f "${SRC_DIR}/build/bin/strata" "${BIN_DIR}/strata.bin"
  if [ -f "${SRC_DIR}/build/bin/strata-ik2" ]; then
    cp -f "${SRC_DIR}/build/bin/strata-ik2" "${BIN_DIR}/strata-ik2.bin"
    chmod +x "${BIN_DIR}/strata-ik2.bin"
    cat > "${BIN_DIR}/strata-ik2" <<EOF
#!/usr/bin/env bash
export LD_LIBRARY_PATH="${LIB_DIR}:\${LD_LIBRARY_PATH:-}"
exec "${BIN_DIR}/strata-ik2.bin" "\$@"
EOF
    chmod +x "${BIN_DIR}/strata-ik2"
    ln -sf "${BIN_DIR}/strata-ik2" "${LOCAL_BIN}/strata-ik2"
  fi
  if [ -f "${SRC_DIR}/build/bin/libstrata_kq.so" ]; then
    cp -f "${SRC_DIR}/build/bin/libstrata_kq.so" "${LIB_DIR}/libstrata_kq.so"
    cp -f "${SRC_DIR}/build/bin/libstrata_kq.so" "${BIN_DIR}/libstrata_kq.so"
  fi
else
  echo "  -> nvcc not found; checking for prebuilt CUDA engine artifacts into ${ENGINE_ROOT}"
  for predir in \
    "${SRC_DIR}/build/bin" \
    "${HOME}/.local/share/strata/components/engine/"*; do
    if [ -x "${predir}/strata" ]; then
      cp -f "${predir}/strata" "${BIN_DIR}/strata.bin"
      if [ -f "${predir}/libstrata_kq.so" ]; then
        cp -f "${predir}/libstrata_kq.so" "${LIB_DIR}/libstrata_kq.so"
        cp -f "${predir}/libstrata_kq.so" "${BIN_DIR}/libstrata_kq.so"
      fi
      break
    fi
  done
fi

if [ ! -x "${BIN_DIR}/strata.bin" ]; then
  echo "ERROR: unable to build or locate strata engine binary" >&2
  exit 1
fi
chmod +x "${BIN_DIR}/strata.bin"

cat > "${BIN_DIR}/strata" <<EOF
#!/usr/bin/env bash
export LD_LIBRARY_PATH="${LIB_DIR}:\${LD_LIBRARY_PATH:-}"
exec "${BIN_DIR}/strata.bin" "\$@"
EOF
chmod +x "${BIN_DIR}/strata"

for prof in \
  "${SRC_DIR}/data/expert-profile.bin" \
  "${SRC_DIR}/expert-profile.bin" \
  "${MODEL_DIR:+${MODEL_DIR}/expert-profile.bin}"; do
  if [ -n "${prof}" ] && [ -f "${prof}" ]; then
    cp -f "${prof}" "${DATA_DIR}/expert-profile.bin"
    break
  fi
done

echo "[4/5] Checking optional relative MTP symlink"
if [ -n "${MODEL_DIR}" ] && [ -d "${MODEL_DIR}/mtp/mtp" ]; then
  for mtp_dir in "${MODEL_DIR}/mtp/mtp/"*; do
    if [ -d "${mtp_dir}" ] && [ -f "${mtp_dir}/mtp-manifest.json" ]; then
      rm -f "${MODEL_DIR}/mtp-rt"
      ln -s "mtp/mtp/$(basename "${mtp_dir}")" "${MODEL_DIR}/mtp-rt"
      break
    fi
  done
fi

echo "[5/5] Wiring \$PATH symlinks in ${LOCAL_BIN}"
if [ -x "${ROOT_DIR}/bin/lostra" ]; then
  ln -sf "${ROOT_DIR}/bin/lostra" "${LOCAL_BIN}/lostra"
fi
ln -sf "${BIN_DIR}/unbiased-strata" "${LOCAL_BIN}/unbiased-strata"
ln -sf "${BIN_DIR}/strata" "${LOCAL_BIN}/strata"

echo "Done:"
ls -l "${LOCAL_BIN}/lostra" "${LOCAL_BIN}/unbiased-strata" "${LOCAL_BIN}/strata" 2>/dev/null || true
