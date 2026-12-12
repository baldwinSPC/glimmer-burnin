// device_handles.h — RAII owners for GPU runtime handles, written against a
// tiny Api trait so the logic is host-testable without CUDA or HIP.
//
// SPDX-License-Identifier: Apache-2.0
// Copyright the Glimmer authors.
//
// SHARED FILE. Byte-identical in every runner that includes it (the CUDA and
// the HIP ones alike: the vendor runtime is reached only through the Api each
// consumer defines), and TestSharedSourcesAreIdentical fails if the copies
// drift. It is duplicated rather than referenced because each runner is its own
// Docker build context and COPY cannot reach outside it.
//
// Why this exists: the runners freed buffers, streams and events by hand, and
// the early-return error paths (CUDA_CHECK in nccl_pair.cu returns straight out
// of the middle of a run) leaked everything allocated so far. A handle that
// frees itself cannot be forgotten on a path nobody has ever run.
//
// Api must provide: Error, Stream, Event typedefs; `static constexpr Error
// kSuccess`; and static allocate(void **, size_t), allocateManaged(void **,
// size_t) (only if used), release(void *), streamCreate(Stream *),
// streamDestroy(Stream), eventCreate(Event *), eventDestroy(Event). Each
// consumer maps these 1:1 onto cudaMalloc/hipMalloc and friends.
//
// All three are move-only and null-tolerant. Access is always explicit through
// get(): an implicit conversion would be silently deduced as the wrapper type by
// variadic launchers such as hipLaunchKernelGGL.

#ifndef GLIMMER_BURNIN_DEVICE_HANDLES_H
#define GLIMMER_BURNIN_DEVICE_HANDLES_H

#include <cstddef>

namespace burnin {
namespace handles {

template <class Api, class T>
class Buffer {
public:
  Buffer() = default;
  ~Buffer() { reset(); }
  Buffer(const Buffer &) = delete;
  Buffer &operator=(const Buffer &) = delete;
  Buffer(Buffer &&o) noexcept : p_(o.p_) { o.p_ = nullptr; }
  Buffer &operator=(Buffer &&o) noexcept {
    if (this != &o) {
      reset();
      p_ = o.p_;
      o.p_ = nullptr;
    }
    return *this;
  }

  // alloc frees any previous allocation, then allocates count elements. On
  // failure the buffer is left empty whatever the runtime wrote to the pointer.
  typename Api::Error alloc(size_t count) {
    reset();
    void *p = nullptr;
    const typename Api::Error e = Api::allocate(&p, count * sizeof(T));
    if (e == Api::kSuccess) p_ = static_cast<T *>(p);
    return e;
  }
  typename Api::Error allocManaged(size_t count) {
    reset();
    void *p = nullptr;
    const typename Api::Error e = Api::allocateManaged(&p, count * sizeof(T));
    if (e == Api::kSuccess) p_ = static_cast<T *>(p);
    return e;
  }
  void reset() {
    if (p_ != nullptr) {
      Api::release(p_);
      p_ = nullptr;
    }
  }
  T *get() const { return p_; }

private:
  T *p_ = nullptr;
};

template <class Api>
class Stream {
public:
  Stream() = default;
  ~Stream() { reset(); }
  Stream(const Stream &) = delete;
  Stream &operator=(const Stream &) = delete;
  Stream(Stream &&o) noexcept : s_(o.s_) { o.s_ = nullptr; }
  Stream &operator=(Stream &&o) noexcept {
    if (this != &o) {
      reset();
      s_ = o.s_;
      o.s_ = nullptr;
    }
    return *this;
  }

  typename Api::Error create() {
    reset();
    typename Api::Stream s = nullptr;
    const typename Api::Error e = Api::streamCreate(&s);
    if (e == Api::kSuccess) s_ = s;
    return e;
  }
  void reset() {
    if (s_ != nullptr) {
      Api::streamDestroy(s_);
      s_ = nullptr;
    }
  }
  typename Api::Stream get() const { return s_; }

private:
  typename Api::Stream s_ = nullptr;
};

template <class Api>
class Event {
public:
  Event() = default;
  ~Event() { reset(); }
  Event(const Event &) = delete;
  Event &operator=(const Event &) = delete;
  Event(Event &&o) noexcept : e_(o.e_) { o.e_ = nullptr; }
  Event &operator=(Event &&o) noexcept {
    if (this != &o) {
      reset();
      e_ = o.e_;
      o.e_ = nullptr;
    }
    return *this;
  }

  typename Api::Error create() {
    reset();
    typename Api::Event ev = nullptr;
    const typename Api::Error err = Api::eventCreate(&ev);
    if (err == Api::kSuccess) e_ = ev;
    return err;
  }
  void reset() {
    if (e_ != nullptr) {
      Api::eventDestroy(e_);
      e_ = nullptr;
    }
  }
  typename Api::Event get() const { return e_; }

private:
  typename Api::Event e_ = nullptr;
};

} // namespace handles
} // namespace burnin

#endif // GLIMMER_BURNIN_DEVICE_HANDLES_H
