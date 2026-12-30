package flow

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf8"

	"sdlc-flow/configs"
	"sdlc-flow/internal/projectpath"
)

const profileLimit = 1 << 20
const linuxProfileExport = "Сохраните вывод sdlc config в файл вне проекта и передайте его через --config FILE"

// В CLI выводим только готовые подсказки. В ошибках парсера и файловой системы
// могут быть приватные пути или фрагменты профиля
type profileHint string

func (h profileHint) Error() string { return string(h) }

func profileMessage(err error) string {
	if hint, ok := err.(profileHint); ok {
		return string(hint)
	}
	switch {
	case errors.Is(err, os.ErrExist):
		return "Файл уже существует. Укажите другой путь через --config FILE"
	case errors.Is(err, os.ErrNotExist):
		if linuxPatchOnly {
			return "Профиль не найден. Проверьте путь. Если нужен новый файл: " + linuxProfileExport
		}
		return "Профиль не найден. Проверьте путь или создайте файл командой sdlc init"
	case errors.Is(err, os.ErrPermission):
		return "Нет доступа к профилю. Проверьте права на файл и папку"
	default:
		return "Не удалось открыть профиль. Проверьте путь и права доступа"
	}
}

func startProfilePath(explicit string) (name string, required bool, err error) {
	name = explicit
	if name == "" {
		name = os.Getenv("SDLC_CONFIG")
	}
	required = name != ""
	if !required {
		base := os.Getenv("XDG_CONFIG_HOME")
		if base == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return "", false, err
			}
			base = filepath.Join(home, ".config")
		}
		if !filepath.IsAbs(base) {
			return "", false, profileHint("Укажите абсолютный путь в XDG_CONFIG_HOME или HOME")
		}
		name = filepath.Join(base, "sdlc", "config.json")
	}
	_, base := filepath.Split(name)
	if !hasText(base) || base == "." || base == ".." || !utf8.ValidString(name) || strings.ContainsAny(name, "\x00\r\n") {
		return "", false, profileHint("Укажите путь к файлу профиля вне проекта")
	}
	if !filepath.IsAbs(name) {
		cwd, err := os.Getwd()
		if err != nil {
			return "", false, err
		}
		name = cwd + "/" + name
	}
	return name, required, nil
}

func openProfileDir(parent string) (*runDirectory, error) {
	dir, err := openDirectory(parent)
	if err != nil {
		return nil, err
	}
	info, err := dir.Stat()
	if err != nil || int(info.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() || info.Mode().Perm()&0022 != 0 {
		dir.Close()
		return nil, profileHint("Выберите папку, которая принадлежит вам, и запретите запись другим пользователям. Подойдут права 0700")
	}
	return &runDirectory{dir: dir}, nil
}

func readStartProfile(repo, name string) (string, []byte, error) {
	parent, base := filepath.Split(name)
	// Сначала раскрываем ссылки, иначе из-за ".." можно открыть другой файл
	parent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return "", nil, err
	}
	resolved := filepath.Join(parent, base)
	repo, err = canonicalRepo(repo)
	if err != nil || projectpath.UnderFold(name, repo) || projectpath.UnderFold(resolved, repo) {
		return "", nil, profileHint("Выберите файл профиля вне папки проекта")
	}
	dir, err := openProfileDir(parent)
	if err != nil {
		return "", nil, err
	}
	defer dir.dir.Close()
	// Открываем профиль через дескриптор папки, чтобы при ее подмене не прочитать другой файл.
	// Нужен обычный файл текущего пользователя без симлинка и дополнительных жестких ссылок
	f, err := dir.file(base, os.O_RDONLY)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil, err
		}
		return "", nil, profileHint("Укажите обычный файл без ссылок. Проверьте, что он принадлежит вам и доступен для чтения")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Mode().Perm()&0022 != 0 {
		return "", nil, profileHint("Запретите другим пользователям менять профиль. Подойдут права 0600")
	}
	data, err := readLimited(f, profileLimit, "profile")
	if len(data) > profileLimit {
		return "", nil, profileHint("Размер профиля не должен превышать 1 МиБ")
	}
	return resolved, data, err
}

func loadStartProfile(repo, explicit string) (string, []byte, *config, error) {
	return startOptions{config: explicit}.loadProfile(repo)
}

func (opts startOptions) loadProfile(repo string) (path string, data []byte, c *config, err error) {
	path, required, err := startProfilePath(opts.config)
	if err != nil {
		return "", nil, nil, err
	}
	// Встроенный профиль берем, только если файла нет по стандартному пути.
	// Lstat отличает битую ссылку от отсутствующего файла
	if !required {
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			path = ""
		} else if err != nil {
			return "", nil, nil, err
		}
	}
	if path == "" {
		data = []byte(configs.DefaultProfile)
	} else if path, data, err = readStartProfile(repo, path); err != nil {
		return "", nil, nil, err
	}
	value, err := strictJSON(data)
	if err != nil {
		return "", nil, nil, profileHint("Проверьте синтаксис JSON и кодировку UTF-8. Убедитесь, что ключи не повторяются")
	}
	c, err = parseProfile(value, true)
	if err != nil {
		switch {
		case strings.HasPrefix(err.Error(), "invalid limit: "), err.Error() == "invalid fields: limits":
			return "", nil, nil, profileHint("В limits нужны целые числа. Для files, input_bytes и output_bytes укажите значения от 1, для plan_retries и repair_retries - от 0")
		case err.Error() == "invalid timeout", err.Error() == "invalid question_timeout":
			return "", nil, nil, profileHint("В timeout укажите число секунд больше 0, в question_timeout - целое число от 1 до 3600")
		case err.Error() == "invalid format_correction", err.Error() == "invalid allow_single_writer":
			return "", nil, nil, profileHint("Для format_correction выберите advisor, direct или off. Для allow_single_writer укажите true или false")
		case err.Error() == "invalid fields: documentation":
			return "", nil, nil, profileHint("В documentation нужен объект. Допустимы только поля max_waves и max_parallel_writers, оба необязательны")
		case err.Error() == "invalid documentation.max_waves":
			return "", nil, nil, profileHint("Для documentation.max_waves укажите 2 или 3")
		case err.Error() == "invalid documentation.max_parallel_writers":
			return "", nil, nil, profileHint("Для documentation.max_parallel_writers укажите целое число от 1 до 5")
		case strings.Contains(err.Error(), "check"), strings.Contains(err.Error(), "RED"):
			if linuxPatchOnly {
				return "", nil, nil, profileHint(`В checks укажите встроенную проверку с argv ["sdlc", "structure"] без параметров пробы. Тесты проекта запускайте в отдельном задании CI`)
			}
			return "", nil, nil, profileHint("В checks нужна хотя бы одна проверка. Если old_code включен, укажите внешнюю команду и коды RED от 1 до 255 в red_exit_codes. Для встроенной проверки уберите probeArgv, fixtureId и probeExitCode")
		default:
			return "", nil, nil, profileHint("Сверьте поля и роли полного профиля с образцом из sdlc config")
		}
	}
	if opts.docs {
		c.enableDocs()
	}
	input, writes, err := parseProfilePaths(c.raw)
	code, tests := writes["code"], writes["tests"]
	if err != nil || validateScopePaths(false, input, code, tests) != nil {
		return "", nil, nil, profileHint("Проверьте списки input_paths, write_paths.code и write_paths.tests. В каждом нужны относительные пути без повторов. Списки code и tests не должны пересекаться")
	}
	if len(writes) != 0 && (len(code)+len(tests) == 0 || !c.allowSingleWriter && (len(code) == 0 || len(tests) == 0)) {
		return "", nil, nil, profileHint("Заполните write_paths.code и write_paths.tests. Если allow_single_writer включен, один список можно оставить пустым")
	}
	return path, data, c, nil
}

func initProfile(explicit string) (string, error) {
	name, _, err := startProfilePath(explicit)
	if err != nil {
		return "", err
	}
	parent, base := filepath.Split(name)
	if err := os.MkdirAll(parent, 0700); err != nil {
		return "", err
	}
	parent, err = filepath.EvalSymlinks(parent)
	if err != nil {
		return "", err
	}
	dir, err := openProfileDir(parent)
	if err != nil {
		return "", err
	}
	defer dir.dir.Close()
	if err := dir.writeNew(base, 0600, []byte(configs.DefaultProfile)); err != nil {
		return "", err
	}
	return filepath.Join(parent, base), dir.sync()
}

const profileUsage = `sdlc config [--resolve DIR]
  Вывести встроенный профиль в JSON. С ним SDLC проверяет только структуру
  файлов и не запускает тесты проекта
  --resolve DIR  Показать, какой профиль выберет SDLC для проекта.
                 Укажите канонический абсолютный путь к папке проекта
sdlc init [--config FILE]
  Создать профиль с правами 0600. Существующий файл SDLC не перезапишет.
  Храните профиль вне проекта. Задать путь можно через --config FILE
  или SDLC_CONFIG. По умолчанию SDLC использует $XDG_CONFIG_HOME/sdlc/config.json
  или ~/.config/sdlc/config.json, если XDG_CONFIG_HOME не задана или пуста`

func resolveProfile(repo string) ([]byte, error) {
	canonical, err := canonicalRepo(repo)
	if err != nil || canonical != repo {
		return nil, profileHint("После --resolve укажите канонический абсолютный путь к папке проекта")
	}
	if info, err := os.Stat(repo); err != nil || !info.IsDir() {
		return nil, profileHint("После --resolve укажите существующую папку проекта")
	}
	path, _, c, err := loadStartProfile(repo, "")
	if err != nil {
		return nil, err
	}
	if path == "" {
		return jsonLine(object{"path": nil, "defaults": c.raw}), nil
	}
	return jsonLine(object{"path": path}), nil
}

func profileCLI(args []string) int {
	var data []byte
	var err error
	switch {
	case len(args) == 2 && (args[1] == "--help" || args[1] == "-h"):
		data = []byte(profileUsage + "\n")
	case len(args) == 1 && args[0] == "config":
		data = []byte(configs.DefaultProfile)
	case len(args) == 3 && args[0] == "config" && args[1] == "--resolve":
		data, err = resolveProfile(args[2])
	case len(args) > 0 && args[0] == "init":
		if linuxPatchOnly {
			fmt.Fprintln(os.Stderr, "Команда init недоступна на Linux.", linuxProfileExport)
			return 3
		}
		var explicit string
		switch {
		case len(args) == 1:
		case len(args) == 2 && strings.HasPrefix(args[1], "--config=") && args[1] != "--config=":
			explicit = strings.TrimPrefix(args[1], "--config=")
		case len(args) == 3 && args[1] == "--config" && args[2] != "" && !strings.HasPrefix(args[2], "-"):
			explicit = args[2]
		default:
			fmt.Fprintln(os.Stderr, profileUsage)
			return 3
		}
		var path string
		path, err = initProfile(explicit)
		data = []byte(path + "\n")
	default:
		if linuxPatchOnly {
			fmt.Fprintln(os.Stderr, "Проверьте параметры команды в sdlc config --help")
		} else {
			fmt.Fprintln(os.Stderr, profileUsage)
		}
		return 3
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "sdlc:", profileMessage(err))
		return 3
	}
	if _, err := os.Stdout.Write(data); err != nil {
		return 3
	}
	return 0
}
