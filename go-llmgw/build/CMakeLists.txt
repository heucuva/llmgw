cmake_minimum_required(VERSION 3.24)
project(LLMGW_XDNA1 LANGUAGES C CXX)
include(FetchContent)

FetchContent_Declare(llama
    URL https://github.com/ggml-org/llama.cpp/archive/29b52d398b294509746ec0a3f28948a3107c0213.zip
    URL_HASH SHA256=2edefe45fdf48b95c9be1bcc1e31a0655581b61a21f162125727f26658c19231)
FetchContent_Declare(phoenix
    URL https://github.com/MirakSalama/phoenix-xdna1-runtime/releases/download/v0.4.0/Phoenix-XDNA1-0.4.0.zip
    URL_HASH SHA256=6f763cb8fe5b21f5b4f804a9c5fd21a0efa74049a62763cbdc7fed1545aec502)
FetchContent_Declare(xrt
    URL https://github.com/Xilinx/XRT/releases/download/2.21.75/xrt_windows_sdk.zip
    URL_HASH SHA256=ccc244c2c423588972ade76142cdc01049477aaa39a35be97e782b97eb7c5295)

set(LLAMA_BUILD_COMMON ON)
set(LLAMA_BUILD_TOOLS ON)
set(LLAMA_BUILD_SERVER ON)
set(LLAMA_OPENSSL OFF)
set(LLAMA_USE_PREBUILT_UI OFF)
FetchContent_MakeAvailable(llama phoenix xrt)

add_library(ggml-phoenix SHARED
    "${phoenix_SOURCE_DIR}/src/ggml-phoenix.cpp"
    "${phoenix_SOURCE_DIR}/src/phoenix_matvec.cpp"
    "${phoenix_SOURCE_DIR}/src/phoenix_prefill.cpp")
target_compile_features(ggml-phoenix PRIVATE cxx_std_17)
target_compile_options(ggml-phoenix PRIVATE /Zc:__cplusplus /utf-8)
target_compile_definitions(ggml-phoenix PRIVATE GGML_BACKEND_DL GGML_BACKEND_BUILD GGML_BACKEND_SHARED)
target_include_directories(ggml-phoenix PRIVATE "${llama_SOURCE_DIR}/ggml/src" "${xrt_SOURCE_DIR}/xrt/include")
target_link_libraries(ggml-phoenix PRIVATE ggml ggml-cpu "${xrt_SOURCE_DIR}/xrt/lib/xrt_coreutil.lib")
set_target_properties(ggml-phoenix PROPERTIES RUNTIME_OUTPUT_DIRECTORY "${CMAKE_BINARY_DIR}/bin")
add_custom_command(TARGET ggml-phoenix POST_BUILD
    COMMAND ${CMAKE_COMMAND} -E copy_directory "${phoenix_SOURCE_DIR}/programs" "$<TARGET_FILE_DIR:ggml-phoenix>/programs"
    VERBATIM)
add_dependencies(llama-cli ggml-phoenix)
add_dependencies(llama-server ggml-phoenix)