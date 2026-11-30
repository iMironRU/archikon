cmake_minimum_required(VERSION 3.20)
project(ArchikonTray CXX)

# Трей «Архикон» — значок в области уведомлений (issue #39). Собирается только
# под Windows и только вместе с оснасткой (тот же job CI).

set(CMAKE_CXX_STANDARD 17)
set(CMAKE_CXX_STANDARD_REQUIRED ON)

if(NOT WIN32)
  message(FATAL_ERROR "Трей собирается только под Windows")
endif()

add_executable(ArchikonTray WIN32
  src/main.cpp
  src/tray.rc
  ../console/src/api.cpp
  ../console/src/json.cpp
)

target_include_directories(ArchikonTray PRIVATE ../console/src)
target_compile_definitions(ArchikonTray PRIVATE UNICODE _UNICODE WIN32_LEAN_AND_MEAN NOMINMAX)
target_compile_options(ArchikonTray PRIVATE /W4 /permissive- /utf-8)
target_link_libraries(ArchikonTray PRIVATE shell32 user32 advapi32 ole32 oleaut32 uuid shlwapi)

# Статический рантайм: на машине заказчика может не быть VC++ Redistributable.
set_property(TARGET ArchikonTray PROPERTY
  MSVC_RUNTIME_LIBRARY "MultiThreaded$<$<CONFIG:Debug>:Debug>")

set_target_properties(ArchikonTray PROPERTIES OUTPUT_NAME "archikon-tray")
