// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// gpudirect-probe: asks the NVIDIA DRIVER which GPUDirect RDMA paths each
// visible GPU supports, and prints the answer as one line per device:
//
//   driver_api_version=<cuDriverGetVersion>
//   devices=<n>
//   device index=<i> bus=<cuDeviceGetPCIBusId> dmabuf=<0|1|-1> gdr=<0|1|-1>
//
// dmabuf is CU_DEVICE_ATTRIBUTE_DMA_BUF_SUPPORTED and gdr is
// CU_DEVICE_ATTRIBUTE_GPU_DIRECT_RDMA_SUPPORTED. -1 means the driver did not
// answer the attribute (a driver older than the attribute), which the wrapper
// reads as "not attested either way", never as "no".
//
// This is the only fact the wrapper cannot read from sysfs: whether the GPU
// itself can be a GPUDirect target. A part whose driver attests 0 for both (an
// integrated part with no separate device memory, such as GB10) is not a
// candidate for the test; a part that attests 1 and still has no working path
// is a misconfigured node, which is a different answer.
//
// Exit status: 0 when every line above was printed; 3 when the driver could
// not be initialised or queried. CUDA_ERROR_NO_DEVICE is not a fault: it
// prints devices=0 and exits 0, and the wrapper decides what that means.
//
// Linked against the driver API only (libcuda.so.1, injected from the host
// driver at runtime). No CUDA runtime, no device code.
#include <cuda.h>
#include <stdio.h>

static const char *errname(CUresult r) {
	const char *s = NULL;
	if (cuGetErrorName(r, &s) != CUDA_SUCCESS || s == NULL) {
		return "unknown";
	}
	return s;
}

static int attr(CUdevice d, CUdevice_attribute a) {
	int v = 0;
	if (cuDeviceGetAttribute(&v, a, d) != CUDA_SUCCESS) {
		return -1;
	}
	return v ? 1 : 0;
}

int main(void) {
	CUresult r = cuInit(0);
	if (r == CUDA_ERROR_NO_DEVICE) {
		printf("devices=0\n");
		return 0;
	}
	if (r != CUDA_SUCCESS) {
		printf("error=cuInit failed: %s (%d)\n", errname(r), (int)r);
		return 3;
	}
	int drv = 0;
	if (cuDriverGetVersion(&drv) == CUDA_SUCCESS) {
		printf("driver_api_version=%d\n", drv);
	}
	int n = 0;
	r = cuDeviceGetCount(&n);
	if (r != CUDA_SUCCESS) {
		printf("error=cuDeviceGetCount failed: %s (%d)\n", errname(r), (int)r);
		return 3;
	}
	printf("devices=%d\n", n);
	for (int i = 0; i < n; i++) {
		CUdevice d;
		r = cuDeviceGet(&d, i);
		if (r != CUDA_SUCCESS) {
			printf("error=cuDeviceGet(%d) failed: %s (%d)\n", i, errname(r), (int)r);
			return 3;
		}
		char bus[64] = {0};
		r = cuDeviceGetPCIBusId(bus, (int)sizeof(bus), d);
		if (r != CUDA_SUCCESS) {
			printf("error=cuDeviceGetPCIBusId(%d) failed: %s (%d)\n", i, errname(r), (int)r);
			return 3;
		}
		printf("device index=%d bus=%s dmabuf=%d gdr=%d\n", i, bus,
		       attr(d, CU_DEVICE_ATTRIBUTE_DMA_BUF_SUPPORTED),
		       attr(d, CU_DEVICE_ATTRIBUTE_GPU_DIRECT_RDMA_SUPPORTED));
	}
	return 0;
}
