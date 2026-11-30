cmake_minimum_required(VERSION 3.20)
project(ArchikonSnapin CXX)

# Оснастка MMC «Архикон» — оболочка над консолью archikon (issue #39).
#
# Собирается только под Windows: MMC — это Windows. Ядро продукта при этом
# кроссплатформенное, и вся логика остаётся в archikon.exe.

set(CMAKE_CXX_STANDARD 17)
set(CMAKE_CXX_STANDARD_REQUIRED ON)

if(NOT WIN32)
  message(FATAL_ERROR "Оснастка MMC собирается только под Windows")
endif()

add_library(ArchikonSnapin SHARED
  src/snapin.cpp
  src/api.cpp
  src/json.cpp
  src/console.rc
  ArchikonSnapin.def
)

# Статический рантайм: на машине заказчика может не быть VC++ Redistributable,
# а оснастка обязана работать сразу после установки.
set_property(TARGET ArchikonSnapin PROPERTY
  MSVC_RUNTIME_LIBRARY "MultiThreaded$<$<CONFIG:Debug>:Debug>")

target_compile_definitions(ArchikonSnapin PRIVATE UNICODE _UNICODE WIN32_LEAN_AND_MEAN NOMINMAX)
target_compile_options(ArchikonSnapin PRIVATE /W4 /permissive- /utf-8)
target_link_libraries(ArchikonSnapin PRIVATE ole32 oleaut32 uuid shlwapi comctl32 shell32 comdlg32 mmc)

set_target_properties(ArchikonSnapin PROPERTIES
  OUTPUT_NAME "ArchikonSnapin"
  PREFIX ""
)

# Тест разбора JSON: на живой оснастке его не поймать, а сломать легко.
add_executable(json_test tests/json_test.cpp src/json.cpp)
target_include_directories(json_test PRIVATE src)
target_compile_definitions(json_test PRIVATE UNICODE _UNICODE WIN32_LEAN_AND_MEAN NOMINMAX)
target_compile_options(json_test PRIVATE /W4 /permissive- /utf-8)

set_property(TARGET json_test PROPERTY
  MSVC_RUNTIME_LIBRARY "MultiThreaded$<$<CONFIG:Debug>:Debug>")

# Дымовая проверка слоя данных: MMC в удалённой сессии не поднять, а данные
# списков проверить надо. Запускается вручную на стенде.
add_executable(ArchikonSnapinSmoke tests/smoke.cpp src/api.cpp src/json.cpp)
target_include_directories(ArchikonSnapinSmoke PRIVATE src)
target_compile_definitions(ArchikonSnapinSmoke PRIVATE UNICODE _UNICODE WIN32_LEAN_AND_MEAN NOMINMAX)
target_compile_options(ArchikonSnapinSmoke PRIVATE /W4 /permissive- /utf-8)
target_link_libraries(ArchikonSnapinSmoke PRIVATE ole32 oleaut32 uuid shlwapi)
set_property(TARGET ArchikonSnapinSmoke PROPERTY
  MSVC_RUNTIME_LIBRARY "MultiThreaded$<$<CONFIG:Debug>:Debug>")

# Харнесс оснастки: гоняет её по протоколу MMC с поддельными интерфейсами.
# Проверяет то, что в удалённой сессии не проверить: дерево, строки, имя узла.
add_executable(component_test tests/component_test.cpp)
target_compile_definitions(component_test PRIVATE UNICODE _UNICODE WIN32_LEAN_AND_MEAN NOMINMAX)
target_compile_options(component_test PRIVATE /W4 /permissive- /utf-8)
target_link_libraries(component_test PRIVATE ole32 oleaut32 uuid shlwapi comctl32)
set_property(TARGET component_test PROPERTY
  MSVC_RUNTIME_LIBRARY "MultiThreaded$<$<CONFIG:Debug>:Debug>")

enable_testing()
add_test(NAME json_test COMMAND json_test)
add_test(NAME component_test COMMAND component_test $<TARGET_FILE:ArchikonSnapin>)
