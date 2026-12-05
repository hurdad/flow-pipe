# ============================================================
# Hardening flags for flow-pipe's shipped binaries
# ============================================================
#
# flowpipe_harden(<target>) adds, as PRIVATE options:
#   -fstack-protector-strong     stack canaries for functions with arrays or
#                                address-taken locals
#   -D_FORTIFY_SOURCE=2          checked libc string/memory calls; only for
#                                optimised configs (it needs -O1+), never with
#                                sanitizers (their interceptors replace the
#                                same calls) or coverage (-O0), and only when
#                                the compiler does not already define it
#                                (Ubuntu's GCC defaults to =3 when optimising;
#                                redefining it would warn and downgrade it)
#   -Wl,-z,relro,-z,now          full RELRO: resolve all symbols at load time
#                                and map the GOT read-only (ELF only)
#
# Used for the runtime library, the flow_runtime executable and the stage
# plugins. Test binaries are left alone.

include_guard(GLOBAL)

include(CheckCXXCompilerFlag)
include(CheckCXXSourceCompiles)

if(CMAKE_CXX_COMPILER_ID MATCHES "Clang|GNU")
    check_cxx_compiler_flag(-fstack-protector-strong FLOWPIPE_HAVE_STACK_PROTECTOR_STRONG)

    set(CMAKE_REQUIRED_FLAGS "-O2")
    check_cxx_source_compiles([=[
#ifndef _FORTIFY_SOURCE
#error "_FORTIFY_SOURCE not predefined"
#endif
int main() { return 0; }
]=] FLOWPIPE_COMPILER_PREDEFINES_FORTIFY)
    unset(CMAKE_REQUIRED_FLAGS)
endif()

function(flowpipe_harden target)
    if(NOT CMAKE_CXX_COMPILER_ID MATCHES "Clang|GNU")
        return()
    endif()

    if(FLOWPIPE_HAVE_STACK_PROTECTOR_STRONG)
        target_compile_options(${target} PRIVATE -fstack-protector-strong)
    endif()

    if(NOT FLOWPIPE_SANITIZERS AND NOT FLOWPIPE_ENABLE_COVERAGE
            AND NOT FLOWPIPE_COMPILER_PREDEFINES_FORTIFY)
        target_compile_definitions(${target} PRIVATE
                $<$<CONFIG:Release,RelWithDebInfo,MinSizeRel>:_FORTIFY_SOURCE=2>)
    endif()

    if(CMAKE_SYSTEM_NAME STREQUAL "Linux")
        target_link_options(${target} PRIVATE LINKER:-z,relro LINKER:-z,now)
    endif()
endfunction()
