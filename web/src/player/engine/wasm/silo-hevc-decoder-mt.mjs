async function createSiloHEVCDecoder(moduleArg = {}) {
  var Module = moduleArg;
  var ENVIRONMENT_IS_WEB = !!globalThis.window;
  var ENVIRONMENT_IS_WORKER = !!globalThis.WorkerGlobalScope;
  var ENVIRONMENT_IS_NODE =
    globalThis.process?.versions?.node && globalThis.process?.type != "renderer";
  var ENVIRONMENT_IS_PTHREAD = ENVIRONMENT_IS_WORKER && globalThis.name == "em-pthread";
  var programArgs = [];
  var thisProgram = "./this.program";
  var quit_ = (status, toThrow) => {
    throw toThrow;
  };
  var _scriptName = import.meta.url;
  var scriptDirectory = "";
  function locateFile(path) {
    if (Module["locateFile"]) {
      return Module["locateFile"](path, scriptDirectory);
    }
    return scriptDirectory + path;
  }
  var readAsync, readBinary;
  if (ENVIRONMENT_IS_WEB || ENVIRONMENT_IS_WORKER) {
    try {
      scriptDirectory = new URL(".", _scriptName).href;
    } catch {}
    {
      if (ENVIRONMENT_IS_WORKER) {
        readBinary = (url) => {
          var xhr = new XMLHttpRequest();
          xhr.open("GET", url, false);
          xhr.responseType = "arraybuffer";
          xhr.send(null);
          return new Uint8Array(xhr.response);
        };
      }
      readAsync = async (url) => {
        var response = await fetch(url, { credentials: "same-origin" });
        if (response.ok) {
          return response.arrayBuffer();
        }
        throw new Error(response.status + " : " + response.url);
      };
    }
  } else {
  }
  var out = console.log.bind(console);
  var err = console.error.bind(console);
  var wasmBinary;
  var wasmModule;
  var ABORT = false;
  var EXITSTATUS;
  class EmscriptenEH {}
  var startWorker;
  if (ENVIRONMENT_IS_PTHREAD) {
    var initializedJS = false;
    self.onunhandledrejection = (e) => {
      throw e.reason || e;
    };
    function handleMessage(e) {
      try {
        var msgData = e.data;
        var cmd = msgData.cmd;
        if (cmd == 1) {
          let messageQueue = [];
          self.onmessage = (e) => messageQueue.push(e);
          startWorker = () => {
            postMessage({ cmd: 3 });
            for (let msg of messageQueue) {
              handleMessage(msg);
            }
            self.onmessage = handleMessage;
          };
          for (const handler of msgData.handlers) {
            if (!Module[handler] || Module[handler].proxy) {
              Module[handler] = (...args) => {
                postMessage({ cmd: 9, handler, args });
              };
              if (handler == "print") out = Module[handler];
              if (handler == "printErr") err = Module[handler];
            }
          }
          wasmMemory = msgData.wasmMemory;
          updateMemoryViews();
          wasmModule = msgData.wasmModule;
          createWasm();
          run();
          startWorker();
        } else if (cmd == 2) {
          establishStackSpace(msgData.pthread_ptr);
          __emscripten_thread_init(msgData.pthread_ptr, 0, 0, 1, 0, 0);
          PThread.threadInitTLS();
          __emscripten_thread_mailbox_await(msgData.pthread_ptr);
          if (!initializedJS) {
            initializedJS = true;
          }
          try {
            invokeEntryPoint(msgData.start_routine, msgData.arg);
          } catch (ex) {
            if (ex != "unwind") {
              throw ex;
            }
          }
        } else if (cmd == 4) {
          if (initializedJS) {
            checkMailbox();
          }
        } else if (cmd) {
          err(`worker: received unknown command ${cmd}`);
          err(msgData);
        }
      } catch (ex) {
        if (runtimeInitialized) __emscripten_thread_crashed();
        throw ex;
      }
    }
    self.onmessage = handleMessage;
  }
  var runtimeInitialized = false;
  function updateMemoryViews() {
    var b = wasmMemory.buffer;
    HEAP8 = new Int8Array(b);
    HEAP16 = new Int16Array(b);
    Module["HEAPU8"] = HEAPU8 = new Uint8Array(b);
    HEAP32 = new Int32Array(b);
    HEAPU32 = new Uint32Array(b);
    HEAPF64 = new Float64Array(b);
    HEAP64 = new BigInt64Array(b);
  }
  function initMemory() {
    if (ENVIRONMENT_IS_PTHREAD) {
      return;
    }
    {
      var INITIAL_MEMORY = 671088640;
      wasmMemory = new WebAssembly.Memory({
        initial: INITIAL_MEMORY / 65536,
        maximum: INITIAL_MEMORY / 65536,
        shared: true,
      });
    }
    updateMemoryViews();
  }
  function preRun() {
    var preRun = Module["preRun"];
    if (preRun) {
      if (typeof preRun == "function") preRun = [preRun];
      onPreRuns.push(...preRun);
    }
    callRuntimeCallbacks(onPreRuns);
  }
  function initRuntime() {
    runtimeInitialized = true;
    if (ENVIRONMENT_IS_PTHREAD) return;
    wasmExports["E"]();
  }
  function postRun() {
    var postRun = Module["postRun"];
    if (postRun) {
      if (typeof postRun == "function") postRun = [postRun];
      onPostRuns.push(...postRun);
    }
    callRuntimeCallbacks(onPostRuns);
  }
  function abort(what) {
    Module["onAbort"]?.(what);
    what = `Aborted(${what})`;
    err(what);
    ABORT = true;
    what += ". Build with -sASSERTIONS for more info.";
    var e = new WebAssembly.RuntimeError(what);
    throw e;
  }
  var wasmBinaryFile;
  function findWasmBinary() {
    if (Module["locateFile"]) {
      return locateFile("silo-hevc-decoder-mt.wasm");
    }
    return new URL("silo-hevc-decoder-mt.wasm", import.meta.url).href;
  }
  function getBinarySync(file) {
    if (readBinary) {
      return readBinary(file);
    }
    throw "both async and sync fetching of the wasm failed";
  }
  async function getWasmBinary(binaryFile) {
    if (!wasmBinary) {
      try {
        var response = await readAsync(binaryFile);
        return new Uint8Array(response);
      } catch {}
    }
    return getBinarySync(binaryFile);
  }
  async function instantiateArrayBuffer(binaryFile, imports) {
    try {
      var binary = await getWasmBinary(binaryFile);
      var instance = await WebAssembly.instantiate(binary, imports);
      return instance;
    } catch (reason) {
      err(`failed to asynchronously prepare wasm: ${reason}`);
      abort(reason);
    }
  }
  async function instantiateAsync(binary, binaryFile, imports) {
    if (!binary) {
      try {
        var response = fetch(binaryFile, { credentials: "same-origin" });
        var instantiationResult = await WebAssembly.instantiateStreaming(response, imports);
        return instantiationResult;
      } catch (reason) {
        err(`wasm streaming compile failed: ${reason}`);
        err("falling back to ArrayBuffer instantiation");
      }
    }
    return instantiateArrayBuffer(binaryFile, imports);
  }
  function getWasmImports() {
    assignWasmImports();
    var imports = { a: wasmImports };
    return imports;
  }
  async function createWasm() {
    function receiveInstance(instance, module) {
      wasmExports = instance.exports;
      registerTLSInit(wasmExports["X"]);
      assignWasmExports(wasmExports);
      wasmModule = module;
      return wasmExports;
    }
    function receiveInstantiationResult(result) {
      return receiveInstance(result["instance"], result["module"]);
    }
    var info = getWasmImports();
    var instantiateWasm = Module["instantiateWasm"];
    if (instantiateWasm) {
      return new Promise((resolve) => {
        instantiateWasm(info, (inst, mod) => resolve(receiveInstance(inst, mod)));
      });
    }
    if (ENVIRONMENT_IS_PTHREAD) {
      var instance = new WebAssembly.Instance(wasmModule, getWasmImports());
      return receiveInstance(instance, wasmModule);
    }
    wasmBinaryFile ??= findWasmBinary();
    var result = await instantiateAsync(wasmBinary, wasmBinaryFile, info);
    var exports = receiveInstantiationResult(result);
    return exports;
  }
  class ExitStatus {
    name = "ExitStatus";
    constructor(status) {
      this.message = `Program terminated with exit(${status})`;
      this.status = status;
    }
  }
  var terminateWorker = (worker) => {
    worker.terminate();
    worker.onmessage = (e) => {};
  };
  var cleanupThread = (pthread_ptr) => {
    var worker = PThread.pthreads[pthread_ptr];
    PThread.returnWorkerToPool(worker);
  };
  var callRuntimeCallbacks = (callbacks) => {
    while (callbacks.length > 0) {
      callbacks.shift()(Module);
    }
  };
  var onPreRuns = [];
  var addOnPreRun = (cb) => onPreRuns.push(cb);
  var dependenciesPromise = null;
  var resolveRunDependencies = async () => dependenciesPromise;
  var runDependencies = 0;
  var dependenciesPromiseResolve = null;
  var removeRunDependency = (id) => {
    runDependencies--;
    Module["monitorRunDependencies"]?.(runDependencies);
    if (!runDependencies) {
      dependenciesPromiseResolve();
    }
  };
  var addRunDependency = (id) => {
    if (!runDependencies) {
      dependenciesPromise = new Promise((resolve) => (dependenciesPromiseResolve = resolve));
    }
    runDependencies++;
    Module["monitorRunDependencies"]?.(runDependencies);
  };
  var spawnThread = (threadParams) => {
    var worker = PThread.getNewWorker();
    if (!worker) {
      return 6;
    }
    PThread.pthreads[threadParams.pthread_ptr] = worker;
    worker.pthread_ptr = threadParams.pthread_ptr;
    var msg = {
      cmd: 2,
      start_routine: threadParams.startRoutine,
      arg: threadParams.arg,
      pthread_ptr: threadParams.pthread_ptr,
    };
    worker.postMessage(msg, threadParams.transferList);
    return 0;
  };
  var runtimeKeepaliveCounter = 0;
  var keepRuntimeAlive = () => noExitRuntime || runtimeKeepaliveCounter > 0;
  var stackSave = () => _emscripten_stack_get_current();
  var stackRestore = (val) => __emscripten_stack_restore(val);
  var stackAlloc = (sz) => __emscripten_stack_alloc(sz);
  var HEAPF64;
  var HEAP64;
  var proxyToMainThread = (funcIndex, emAsmAddr, proxyMode, ...callArgs) => {
    var bufSize = 8 * callArgs.length * 2;
    var sp = stackSave();
    var args = stackAlloc(bufSize);
    var b = args >> 3;
    for (var arg of callArgs) {
      if (typeof arg == "bigint") {
        HEAP64[b++] = 1n;
        HEAP64[b++] = arg;
      } else {
        HEAP64[b++] = 0n;
        HEAPF64[b++] = arg;
      }
    }
    var rtn = __emscripten_run_js_on_main_thread(funcIndex, emAsmAddr, bufSize, args, proxyMode);
    stackRestore(sp);
    return rtn;
  };
  function _proc_exit(code) {
    if (ENVIRONMENT_IS_PTHREAD) return proxyToMainThread(0, 0, 1, code);
    EXITSTATUS = code;
    if (!keepRuntimeAlive()) {
      PThread.terminateAllThreads();
      Module["onExit"]?.(code);
      ABORT = true;
    }
    quit_(code, new ExitStatus(code));
  }
  function exitOnMainThread(returnCode) {
    if (ENVIRONMENT_IS_PTHREAD) return proxyToMainThread(1, 0, 0, returnCode);
    _exit(returnCode);
  }
  var exitJS = (status, implicit) => {
    EXITSTATUS = status;
    if (ENVIRONMENT_IS_PTHREAD) {
      exitOnMainThread(status);
      throw "unwind";
    }
    _proc_exit(status);
  };
  var _exit = exitJS;
  var waitAsyncPolyfilled =
    !Atomics.waitAsync ||
    (globalThis.navigator?.userAgent &&
      Number((navigator.userAgent.match(/Chrom(e|ium)\/([0-9]+)\./) || [])[2]) < 91);
  var HEAP32;
  var PThread = {
    unusedWorkers: [],
    tlsInitFunctions: [],
    pthreads: {},
    init() {
      if (!ENVIRONMENT_IS_PTHREAD) {
        PThread.initMainThread();
      }
    },
    initMainThread() {
      var pthreadPoolSize = 8;
      while (pthreadPoolSize--) {
        PThread.allocateUnusedWorker();
      }
      addOnPreRun(async () => {
        var pthreadPoolReady = PThread.loadWasmModuleToAllWorkers();
        addRunDependency("loading-workers");
        await pthreadPoolReady;
        removeRunDependency("loading-workers");
      });
    },
    terminateAllThreads: () => {
      for (var worker of Object.values(PThread.pthreads)) {
        terminateWorker(worker);
      }
      for (var worker of PThread.unusedWorkers) {
        terminateWorker(worker);
      }
      PThread.unusedWorkers = [];
      PThread.pthreads = {};
    },
    clearMailboxAwait: (pthread_ptr) => {
      if (!waitAsyncPolyfilled) {
        Atomics.notify(HEAP32, pthread_ptr >> 2);
      }
    },
    terminateRuntime: () => {
      PThread.terminateAllThreads();
      var pthread_ptr = _pthread_self();
      ___set_thread_state(0, 0, 0, 1);
      PThread.clearMailboxAwait(pthread_ptr);
    },
    returnWorkerToPool: (worker) => {
      var pthread_ptr = worker.pthread_ptr;
      delete PThread.pthreads[pthread_ptr];
      PThread.unusedWorkers.push(worker);
      worker.pthread_ptr = 0;
      PThread.clearMailboxAwait(pthread_ptr);
      __emscripten_thread_free_data(pthread_ptr);
    },
    threadInitTLS() {
      PThread.tlsInitFunctions.forEach((f) => f());
    },
    loadWasmModuleToWorker: (worker) =>
      new Promise((onFinishedLoading) => {
        worker.onmessage = (e) => {
          var d = e.data;
          var cmd = d.cmd;
          if (d.targetThread && d.targetThread != _pthread_self()) {
            var targetWorker = PThread.pthreads[d.targetThread];
            targetWorker?.postMessage(d);
            return;
          }
          if (d === "setimmediate" || d === "_si") {
            worker.postMessage(d);
            return;
          }
          switch (cmd) {
            case 4:
              checkMailbox();
              break;
            case 5:
              spawnThread(d);
              break;
            case 6:
              callUserCallback(() => cleanupThread(d.thread));
              break;
            case 3:
              onFinishedLoading(worker);
              break;
            case 9:
              Module[d.handler](...d.args);
              break;
            default:
              if (cmd) err(`worker sent an unknown command ${cmd}`);
          }
        };
        worker.onerror = (e) => {
          var message = "worker sent an error!";
          err(`${message} ${e.filename}:${e.lineno}: ${e.message}`);
          throw e;
        };
        var handlers = [];
        var knownHandlers = ["onExit", "onAbort", "print", "printErr"];
        for (var handler of knownHandlers) {
          if (Module.propertyIsEnumerable(handler)) {
            handlers.push(handler);
          }
        }
        worker.postMessage({ cmd: 1, handlers, wasmMemory, wasmModule });
      }),
    async loadWasmModuleToAllWorkers() {
      if (ENVIRONMENT_IS_PTHREAD) {
        return;
      }
      let pthreadPoolReady = Promise.all(PThread.unusedWorkers.map(PThread.loadWasmModuleToWorker));
      return pthreadPoolReady;
    },
    allocateUnusedWorker() {
      var worker;
      worker = new Worker(new URL("silo-hevc-decoder-mt.mjs", import.meta.url), {
        type: "module",
        name: "em-pthread",
      });
      PThread.unusedWorkers.push(worker);
      return worker;
    },
    getNewWorker() {
      if (PThread.unusedWorkers.length == 0) {
        return;
      }
      return PThread.unusedWorkers.pop();
    },
  };
  var onPostRuns = [];
  var HEAPU32;
  function establishStackSpace(pthread_ptr) {
    var stackHigh = HEAPU32[(pthread_ptr + 48) >> 2];
    var stackSize = HEAPU32[(pthread_ptr + 52) >> 2];
    var stackLow = stackHigh - stackSize;
    _emscripten_stack_set_limits(stackHigh, stackLow);
    stackRestore(stackHigh);
  }
  var wasmTableMirror = [];
  var getWasmTableEntry = (funcPtr) => {
    var func = wasmTableMirror[funcPtr];
    if (!func) {
      wasmTableMirror[funcPtr] = func = wasmTable.get(funcPtr);
    }
    return func;
  };
  var invokeEntryPoint = (ptr, arg) => {
    runtimeKeepaliveCounter = 0;
    noExitRuntime = 0;
    var result = getWasmTableEntry(ptr)(arg);
    function finish(result) {
      if (keepRuntimeAlive()) {
        EXITSTATUS = result;
        return;
      }
      __emscripten_thread_exit(result);
    }
    finish(result);
  };
  var noExitRuntime = true;
  var registerTLSInit = (tlsInitFunc) => PThread.tlsInitFunctions.push(tlsInitFunc);
  var wasmMemory;
  function pthreadCreateProxied(pthread_ptr, attr, startRoutine, arg) {
    if (ENVIRONMENT_IS_PTHREAD)
      return proxyToMainThread(2, 0, 1, pthread_ptr, attr, startRoutine, arg);
    return ___pthread_create_js(pthread_ptr, attr, startRoutine, arg);
  }
  var _emscripten_has_threading_support = () => !!globalThis.SharedArrayBuffer;
  var ___pthread_create_js = (pthread_ptr, attr, startRoutine, arg) => {
    if (!_emscripten_has_threading_support()) {
      return 6;
    }
    var transferList = [];
    var error = 0;
    if (ENVIRONMENT_IS_PTHREAD && (!transferList.length || error)) {
      return pthreadCreateProxied(pthread_ptr, attr, startRoutine, arg);
    }
    if (error) return error;
    var threadParams = { startRoutine, pthread_ptr, arg, transferList };
    if (ENVIRONMENT_IS_PTHREAD) {
      threadParams.cmd = 5;
      postMessage(threadParams, transferList);
      return 0;
    }
    return spawnThread(threadParams);
  };
  var UTF8Decoder = globalThis.TextDecoder && new TextDecoder();
  var findStringEnd = (heapOrArray, idx, maxBytesToRead, ignoreNul) => {
    var maxIdx = idx + maxBytesToRead;
    if (ignoreNul) return maxIdx;
    while (heapOrArray[idx] && !(idx >= maxIdx)) ++idx;
    return idx;
  };
  var UTF8ArrayToString = (heapOrArray, idx = 0, maxBytesToRead, ignoreNul) => {
    var endPtr = findStringEnd(heapOrArray, idx, maxBytesToRead, ignoreNul);
    if (endPtr - idx > 16 && heapOrArray.buffer && UTF8Decoder) {
      return UTF8Decoder.decode(
        heapOrArray.buffer instanceof ArrayBuffer
          ? heapOrArray.subarray(idx, endPtr)
          : heapOrArray.slice(idx, endPtr),
      );
    }
    var str = "";
    while (idx < endPtr) {
      var u0 = heapOrArray[idx++];
      if (!(u0 & 128)) {
        str += String.fromCharCode(u0);
        continue;
      }
      var u1 = heapOrArray[idx++] & 63;
      if ((u0 & 224) == 192) {
        str += String.fromCharCode(((u0 & 31) << 6) | u1);
        continue;
      }
      var u2 = heapOrArray[idx++] & 63;
      if ((u0 & 240) == 224) {
        u0 = ((u0 & 15) << 12) | (u1 << 6) | u2;
      } else {
        u0 = ((u0 & 7) << 18) | (u1 << 12) | (u2 << 6) | (heapOrArray[idx++] & 63);
      }
      if (u0 < 65536) {
        str += String.fromCharCode(u0);
      } else {
        var ch = u0 - 65536;
        str += String.fromCharCode(55296 | (ch >> 10), 56320 | (ch & 1023));
      }
    }
    return str;
  };
  var HEAPU8;
  var UTF8ToString = (ptr, maxBytesToRead, ignoreNul) =>
    ptr ? UTF8ArrayToString(HEAPU8, ptr, maxBytesToRead, ignoreNul) : "";
  var SYSCALLS = {
    varargs: undefined,
    getStr(ptr) {
      var ret = UTF8ToString(ptr);
      return ret;
    },
  };
  function ___syscall_fcntl64(fd, cmd, varargs) {
    if (ENVIRONMENT_IS_PTHREAD) return proxyToMainThread(3, 0, 1, fd, cmd, varargs);
    SYSCALLS.varargs = varargs;
    return 0;
  }
  function ___syscall_ioctl(fd, op, varargs) {
    if (ENVIRONMENT_IS_PTHREAD) return proxyToMainThread(4, 0, 1, fd, op, varargs);
    SYSCALLS.varargs = varargs;
    return 0;
  }
  function ___syscall_openat(dirfd, path, flags, varargs) {
    if (ENVIRONMENT_IS_PTHREAD) return proxyToMainThread(5, 0, 1, dirfd, path, flags, varargs);
    SYSCALLS.varargs = varargs;
  }
  var __abort_js = () => abort("");
  var __emscripten_init_main_thread_js = (tb) => {
    var can_block = !ENVIRONMENT_IS_WEB;
    __emscripten_thread_init(tb, !ENVIRONMENT_IS_WORKER, 1, can_block, 65536, false);
    PThread.threadInitTLS();
  };
  var handleException = (e) => {
    if (e instanceof ExitStatus || e == "unwind") {
      return EXITSTATUS;
    }
    quit_(1, e);
  };
  var maybeExit = () => {
    if (!keepRuntimeAlive()) {
      try {
        if (ENVIRONMENT_IS_PTHREAD) {
          if (_pthread_self()) __emscripten_thread_exit(EXITSTATUS);
          return;
        }
        _exit(EXITSTATUS);
      } catch (e) {
        handleException(e);
      }
    }
  };
  var callUserCallback = (func, ...args) => {
    if (ABORT) {
      return;
    }
    try {
      return func(...args);
    } catch (e) {
      handleException(e);
    } finally {
      maybeExit();
    }
  };
  var __emscripten_thread_mailbox_await = (pthread_ptr) => {
    if (!waitAsyncPolyfilled) {
      var wait = Atomics.waitAsync(HEAP32, pthread_ptr >> 2, pthread_ptr);
      wait.value.then(checkMailbox);
      var waitingAsync = pthread_ptr + 112;
      Atomics.store(HEAP32, waitingAsync >> 2, 1);
    }
  };
  var checkMailbox = () => {
    var pthread_ptr = _pthread_self();
    if (!pthread_ptr) return;
    callUserCallback(() => {
      __emscripten_thread_mailbox_await(pthread_ptr);
      __emscripten_check_mailbox();
    });
  };
  var __emscripten_notify_mailbox_postmessage = (targetThread, currThreadId) => {
    if (targetThread == currThreadId) {
      setTimeout(checkMailbox);
    } else if (ENVIRONMENT_IS_PTHREAD) {
      postMessage({ targetThread, cmd: 4 });
    } else {
      var worker = PThread.pthreads[targetThread];
      if (!worker) {
        return;
      }
      worker.postMessage({ cmd: 4 });
    }
  };
  var proxiedJSCallArgs = [];
  var __emscripten_receive_on_main_thread_js = (
    funcIndex,
    emAsmAddr,
    callingThread,
    bufSize,
    args,
    ctx,
    ctxArgs,
  ) => {
    proxiedJSCallArgs.length = 0;
    var b = args >> 3;
    var end = (args + bufSize) >> 3;
    while (b < end) {
      var arg;
      if (HEAP64[b++]) {
        arg = HEAP64[b++];
      } else {
        arg = HEAPF64[b++];
      }
      proxiedJSCallArgs.push(arg);
    }
    var func = proxiedFunctionTable[funcIndex];
    PThread.currentProxiedOperationCallerThread = callingThread;
    var rtn = func(...proxiedJSCallArgs);
    PThread.currentProxiedOperationCallerThread = 0;
    if (ctx) {
      Promise.resolve(rtn).then((rtn) =>
        __emscripten_run_js_on_main_thread_done(ctx, ctxArgs, rtn),
      );
      return;
    }
    return rtn;
  };
  var __emscripten_runtime_keepalive_clear = () => {
    noExitRuntime = false;
    runtimeKeepaliveCounter = 0;
  };
  var __emscripten_thread_cleanup = (thread) => {
    if (!ENVIRONMENT_IS_PTHREAD) cleanupThread(thread);
    else postMessage({ cmd: 6, thread });
  };
  var __emscripten_thread_set_strongref = (thread) => {};
  var timers = {};
  var _emscripten_get_now = () => performance.timeOrigin + performance.now();
  function __setitimer_js(which, timeout_ms) {
    if (ENVIRONMENT_IS_PTHREAD) return proxyToMainThread(6, 0, 1, which, timeout_ms);
    if (timers[which]) {
      clearTimeout(timers[which].id);
      delete timers[which];
    }
    if (!timeout_ms) return 0;
    var id = setTimeout(() => {
      delete timers[which];
      callUserCallback(__emscripten_timeout, which, _emscripten_get_now());
    }, timeout_ms);
    timers[which] = { id, timeout_ms };
    return 0;
  }
  var _emscripten_date_now = () => Date.now();
  var nowIsMonotonic = 1;
  var checkWasiClock = (clock_id) => clock_id >= 0 && clock_id <= 3;
  var INT53_MAX = 9007199254740992;
  var INT53_MIN = -9007199254740992;
  var bigintToI53Checked = (num) => (num < INT53_MIN || num > INT53_MAX ? NaN : Number(num));
  function _clock_time_get(clk_id, ignored_precision, ptime) {
    ignored_precision = bigintToI53Checked(ignored_precision);
    if (!checkWasiClock(clk_id)) {
      return 28;
    }
    var now;
    if (clk_id === 0) {
      now = _emscripten_date_now();
    } else if (nowIsMonotonic) {
      now = _emscripten_get_now();
    } else {
      return 52;
    }
    var nsec = Math.round(now * 1e6);
    HEAP64[ptime >> 3] = BigInt(nsec);
    return 0;
  }
  var _emscripten_check_blocking_allowed = () => {};
  var runtimeKeepalivePush = () => {
    runtimeKeepaliveCounter += 1;
  };
  var _emscripten_exit_with_live_runtime = () => {
    runtimeKeepalivePush();
    throw "unwind";
  };
  var _emscripten_num_logical_cores = () => navigator["hardwareConcurrency"];
  var _emscripten_resize_heap = (requestedSize) => {
    var oldSize = HEAPU8.length;
    requestedSize >>>= 0;
    return false;
  };
  var ENV = {};
  var getExecutableName = () => thisProgram;
  var getEnvStrings = () => {
    if (!getEnvStrings.strings) {
      var lang = (globalThis.navigator?.language ?? "C").replace("-", "_") + ".UTF-8";
      var env = {
        USER: "web_user",
        LOGNAME: "web_user",
        PATH: "/",
        PWD: "/",
        HOME: "/home/web_user",
        LANG: lang,
        _: getExecutableName(),
      };
      for (var x in ENV) {
        if (ENV[x] === undefined) delete env[x];
        else env[x] = ENV[x];
      }
      var strings = [];
      for (var x in env) {
        strings.push(`${x}=${env[x]}`);
      }
      getEnvStrings.strings = strings;
    }
    return getEnvStrings.strings;
  };
  var stringToUTF8Array = (str, heap, outIdx, maxBytesToWrite) => {
    if (!(maxBytesToWrite > 0)) return 0;
    var startIdx = outIdx;
    var endIdx = outIdx + maxBytesToWrite - 1;
    for (var i = 0; i < str.length; ++i) {
      var u = str.codePointAt(i);
      if (u <= 127) {
        if (outIdx >= endIdx) break;
        heap[outIdx++] = u;
      } else if (u <= 2047) {
        if (outIdx + 1 >= endIdx) break;
        heap[outIdx++] = 192 | (u >> 6);
        heap[outIdx++] = 128 | (u & 63);
      } else if (u <= 65535) {
        if (outIdx + 2 >= endIdx) break;
        heap[outIdx++] = 224 | (u >> 12);
        heap[outIdx++] = 128 | ((u >> 6) & 63);
        heap[outIdx++] = 128 | (u & 63);
      } else {
        if (outIdx + 3 >= endIdx) break;
        heap[outIdx++] = 240 | (u >> 18);
        heap[outIdx++] = 128 | ((u >> 12) & 63);
        heap[outIdx++] = 128 | ((u >> 6) & 63);
        heap[outIdx++] = 128 | (u & 63);
        i++;
      }
    }
    heap[outIdx] = 0;
    return outIdx - startIdx;
  };
  var stringToUTF8 = (str, outPtr, maxBytesToWrite) =>
    stringToUTF8Array(str, HEAPU8, outPtr, maxBytesToWrite);
  function _environ_get(__environ, environ_buf) {
    if (ENVIRONMENT_IS_PTHREAD) return proxyToMainThread(7, 0, 1, __environ, environ_buf);
    var bufSize = 0;
    var envp = 0;
    for (var string of getEnvStrings()) {
      var ptr = environ_buf + bufSize;
      HEAPU32[(__environ + envp) >> 2] = ptr;
      bufSize += stringToUTF8(string, ptr, Infinity) + 1;
      envp += 4;
    }
    return 0;
  }
  var lengthBytesUTF8 = (str) => {
    var len = 0;
    for (var i = 0; i < str.length; ++i) {
      var c = str.charCodeAt(i);
      if (c <= 127) {
        len++;
      } else if (c <= 2047) {
        len += 2;
      } else if (c >= 55296 && c <= 57343) {
        len += 4;
        ++i;
      } else {
        len += 3;
      }
    }
    return len;
  };
  function _environ_sizes_get(penviron_count, penviron_buf_size) {
    if (ENVIRONMENT_IS_PTHREAD)
      return proxyToMainThread(8, 0, 1, penviron_count, penviron_buf_size);
    var strings = getEnvStrings();
    HEAPU32[penviron_count >> 2] = strings.length;
    var bufSize = 0;
    for (var string of strings) {
      bufSize += lengthBytesUTF8(string) + 1;
    }
    HEAPU32[penviron_buf_size >> 2] = bufSize;
    return 0;
  }
  function _fd_close(fd) {
    if (ENVIRONMENT_IS_PTHREAD) return proxyToMainThread(9, 0, 1, fd);
    return 52;
  }
  var HEAP8;
  var HEAP16;
  function _fd_fdstat_get(fd, pbuf) {
    if (ENVIRONMENT_IS_PTHREAD) return proxyToMainThread(10, 0, 1, fd, pbuf);
    var rightsBase = 0;
    var rightsInheriting = 0;
    var flags = 0;
    {
      var type = 2;
      if (fd == 0) {
        rightsBase = 2;
      } else if (fd == 1 || fd == 2) {
        rightsBase = 64;
      }
      flags = 1;
    }
    HEAP8[pbuf] = type;
    HEAP16[(pbuf + 2) >> 1] = flags;
    HEAP64[(pbuf + 8) >> 3] = BigInt(rightsBase);
    HEAP64[(pbuf + 16) >> 3] = BigInt(rightsInheriting);
    return 0;
  }
  function _fd_read(fd, iov, iovcnt, pnum) {
    if (ENVIRONMENT_IS_PTHREAD) return proxyToMainThread(11, 0, 1, fd, iov, iovcnt, pnum);
    return 52;
  }
  function _fd_seek(fd, offset, whence, newOffset) {
    if (ENVIRONMENT_IS_PTHREAD) return proxyToMainThread(12, 0, 1, fd, offset, whence, newOffset);
    offset = bigintToI53Checked(offset);
    return 70;
  }
  var printCharBuffers = [null, [], []];
  var printChar = (stream, curr) => {
    var buffer = printCharBuffers[stream];
    if (!curr || curr === 10) {
      (stream === 1 ? out : err)(UTF8ArrayToString(buffer));
      buffer.length = 0;
    } else {
      buffer.push(curr);
    }
  };
  function _fd_write(fd, iov, iovcnt, pnum) {
    if (ENVIRONMENT_IS_PTHREAD) return proxyToMainThread(13, 0, 1, fd, iov, iovcnt, pnum);
    var num = 0;
    for (var i = 0; i < iovcnt; i++) {
      var ptr = HEAPU32[iov >> 2];
      var len = HEAPU32[(iov + 4) >> 2];
      iov += 8;
      for (var j = 0; j < len; j++) {
        printChar(fd, HEAPU8[ptr + j]);
      }
      num += len;
    }
    HEAPU32[pnum >> 2] = num;
    return 0;
  }
  PThread.init();
  {
    initMemory();
    if (Module["noExitRuntime"]) noExitRuntime = Module["noExitRuntime"];
    if (Module["print"]) out = Module["print"];
    if (Module["printErr"]) err = Module["printErr"];
    if (Module["arguments"]) programArgs = Module["arguments"];
    if (Module["thisProgram"]) thisProgram = Module["thisProgram"];
    var preInit = Module["preInit"];
    if (preInit) {
      if (typeof preInit == "function") Module["preInit"] = preInit = [preInit];
      while (preInit.length > 0) {
        preInit.shift()();
      }
    }
  }
  Module["PThread"] = PThread;
  var proxiedFunctionTable = [
    _proc_exit,
    exitOnMainThread,
    pthreadCreateProxied,
    ___syscall_fcntl64,
    ___syscall_ioctl,
    ___syscall_openat,
    __setitimer_js,
    _environ_get,
    _environ_sizes_get,
    _fd_close,
    _fd_fdstat_get,
    _fd_read,
    _fd_seek,
    _fd_write,
  ];
  var _hevc_close,
    _hevc_open,
    _hevc_packet_buffer,
    _hevc_send,
    _hevc_drain,
    _hevc_receive,
    _hevc_set_defer_sao,
    _hevc_sao,
    _hevc_sao_log2_ctb_size,
    _hevc_height,
    _hevc_pts,
    _hevc_duration,
    _hevc_range,
    _hevc_plane,
    _hevc_stride,
    _free,
    _malloc,
    __emscripten_tls_init,
    _pthread_self,
    __emscripten_thread_init,
    ___set_thread_state,
    __emscripten_thread_crashed,
    __emscripten_run_js_on_main_thread_done,
    __emscripten_run_js_on_main_thread,
    __emscripten_thread_free_data,
    __emscripten_thread_exit,
    __emscripten_timeout,
    __emscripten_check_mailbox,
    _emscripten_stack_set_limits,
    __emscripten_stack_restore,
    __emscripten_stack_alloc,
    _emscripten_stack_get_current,
    _ff_h264_cabac_tables,
    __indirect_function_table,
    wasmTable;
  function assignWasmExports(wasmExports) {
    _hevc_close = Module["_hevc_close"] = wasmExports["F"];
    _hevc_open = Module["_hevc_open"] = wasmExports["G"];
    _hevc_packet_buffer = Module["_hevc_packet_buffer"] = wasmExports["H"];
    _hevc_send = Module["_hevc_send"] = wasmExports["I"];
    _hevc_drain = Module["_hevc_drain"] = wasmExports["J"];
    _hevc_receive = Module["_hevc_receive"] = wasmExports["K"];
    _hevc_set_defer_sao = Module["_hevc_set_defer_sao"] = wasmExports["L"];
    _hevc_sao = Module["_hevc_sao"] = wasmExports["M"];
    _hevc_sao_log2_ctb_size = Module["_hevc_sao_log2_ctb_size"] = wasmExports["N"];
    _hevc_height = Module["_hevc_height"] = wasmExports["O"];
    _hevc_pts = Module["_hevc_pts"] = wasmExports["P"];
    _hevc_duration = Module["_hevc_duration"] = wasmExports["Q"];
    _hevc_range = Module["_hevc_range"] = wasmExports["R"];
    _hevc_plane = Module["_hevc_plane"] = wasmExports["S"];
    _hevc_stride = Module["_hevc_stride"] = wasmExports["T"];
    _free = Module["_free"] = wasmExports["V"];
    _malloc = Module["_malloc"] = wasmExports["W"];
    __emscripten_tls_init = wasmExports["X"];
    _pthread_self = wasmExports["Y"];
    __emscripten_thread_init = wasmExports["_"];
    ___set_thread_state = wasmExports["$"];
    __emscripten_thread_crashed = wasmExports["aa"];
    __emscripten_run_js_on_main_thread_done = wasmExports["ba"];
    __emscripten_run_js_on_main_thread = wasmExports["ca"];
    __emscripten_thread_free_data = wasmExports["da"];
    __emscripten_thread_exit = wasmExports["ea"];
    __emscripten_timeout = wasmExports["fa"];
    __emscripten_check_mailbox = wasmExports["ga"];
    _emscripten_stack_set_limits = wasmExports["ha"];
    __emscripten_stack_restore = wasmExports["ia"];
    __emscripten_stack_alloc = wasmExports["ja"];
    _emscripten_stack_get_current = wasmExports["ka"];
    _ff_h264_cabac_tables = Module["_ff_h264_cabac_tables"] = wasmExports["U"].value;
    __indirect_function_table = wasmTable = wasmExports["Z"];
  }
  var wasmImports;
  function assignWasmImports() {
    wasmImports = {
      u: ___pthread_create_js,
      c: ___syscall_fcntl64,
      D: ___syscall_ioctl,
      w: ___syscall_openat,
      k: __abort_js,
      z: __emscripten_init_main_thread_js,
      r: __emscripten_notify_mailbox_postmessage,
      f: __emscripten_receive_on_main_thread_js,
      o: __emscripten_runtime_keepalive_clear,
      d: __emscripten_thread_cleanup,
      y: __emscripten_thread_mailbox_await,
      h: __emscripten_thread_set_strongref,
      p: __setitimer_js,
      j: _clock_time_get,
      e: _emscripten_check_blocking_allowed,
      i: _emscripten_date_now,
      g: _emscripten_exit_with_live_runtime,
      b: _emscripten_get_now,
      s: _emscripten_num_logical_cores,
      q: _emscripten_resize_heap,
      B: _environ_get,
      C: _environ_sizes_get,
      t: _exit,
      v: _fd_close,
      A: _fd_fdstat_get,
      m: _fd_read,
      x: _fd_seek,
      l: _fd_write,
      a: wasmMemory,
      n: _proc_exit,
    };
  }
  async function run() {
    if (ENVIRONMENT_IS_PTHREAD) {
      initRuntime();
      return;
    }
    preRun();
    if (runDependencies) {
      await resolveRunDependencies();
    }
    var setStatus = Module["setStatus"];
    if (setStatus) {
      setStatus("Running...");
      await new Promise((resolve) => setTimeout(resolve, 1));
      setTimeout(setStatus, 1, "");
    }
    if (ABORT) return;
    initRuntime();
    Module["onRuntimeInitialized"]?.();
    postRun();
  }
  var wasmExports;
  if (!ENVIRONMENT_IS_PTHREAD) {
    wasmExports = await createWasm();
    await run();
  }
  return Module;
}
export default createSiloHEVCDecoder;
var isPthread = globalThis.name == "em-pthread";
isPthread && createSiloHEVCDecoder();
