vim9script

var chat = -1
var first = 1
var session = ''
var project = ''
var worker: job
var busy = false
var settings: dict<string> = {}

def Write(text: string)
    if !bufloaded(chat)
        return
    endif
    var lines = split(text, "\n", true)
    setbufvar(chat, '&modifiable', 1)
    setbufline(chat, '$', getbufline(chat, '$')[0] .. remove(lines, 0))
    if !empty(lines)
        appendbufline(chat, '$', lines)
    endif
    setbufvar(chat, '&modifiable', !busy)
    if bufnr() == chat
        cursor(line('$'), 1)
    endif
enddef

def Finish(status: string)
    busy = false
    Write("\n[" .. status .. "]\n\n")
    if bufloaded(chat)
        first = getbufinfo(chat)[0].linecount
    endif
enddef

def Stream(ch: channel, data: dict<any>)
    if has_key(data, 'session')
        session = data.session
        Write('[session: ' .. session .. "]\n")
    elseif has_key(data, 'text')
        Write(data.text)
    endif
enddef

def Diagnostic(ch: channel, message: string)
    if busy && ch == job_getchannel(worker)
        Write(message .. "\n")
    endif
enddef

def Done(ch: channel, data: dict<any>)
    Finish(has_key(data, 'error') ? 'error: ' .. data.error : data.status)
enddef

def Closed(ch: channel)
    if busy && ch == job_getchannel(worker)
        Finish('job ended unexpectedly')
    endif
enddef

def Wipe(buf: number)
    if buf == chat
        chat = -1
        if busy
            job_stop(worker)
        endif
    endif
enddef

def Read(args: string): list<any>
    var result = system('aiw ' .. args)
    if v:shell_error
        throw trim(result)
    endif
    return json_decode(result)
enddef

def Command(raw: string): string
    var args: any
    try
        args = json_decode(raw)
    catch
        return '[tool arguments] ' .. raw
    endtry
    if type(args) == v:t_dict && type(get(args, 'command')) == v:t_string
        return '$ ' .. args.command
    endif
    return '[tool arguments] ' .. raw
enddef

def History(name: string): list<string>
    if name == ''
        return []
    endif
    var lines = ['[session: ' .. name .. ']', '']
    for turn in Read('-history ' .. shellescape(name))
        add(lines, '[user]')
        extend(lines, split(turn.user, "\n", true))
        for msg in turn.replies ?? []
            if msg.role == 'assistant'
                add(lines, '[assistant]')
            endif
            if msg.content != ''
                extend(lines, split(msg.content, "\n", true))
            endif
            for call in get(msg, 'tool_calls', [])
                extend(lines, split(Command(call.function.arguments), "\n", true))
            endfor
        endfor
        if has_key(turn, 'partial')
            add(lines, '[interrupted]')
            extend(lines, split(turn.partial, "\n", true))
        endif
        add(lines, '')
    endfor
    return lines
enddef

def Show(name: string)
    if bufloaded(chat) && getcwd() == project && (name == '' || name == session)
        if bufwinid(chat) < 0
            execute 'sbuffer' chat
        else
            win_gotoid(bufwinid(chat))
        endif
        return
    endif
    if busy
        echoerr 'Aiw is running'
        return
    endif
    if bufloaded(chat) && trim(join(getbufline(chat, first, '$'), "\n")) != ''
        echoerr 'Unsent prompt in Aiw'
        return
    endif
    var lines = History(name)
    var previous = chat
    project = getcwd()
    session = name
    new
    chat = bufnr()
    if previous > 0 && bufexists(previous)
        execute 'bwipeout ' .. previous
    endif
    setlocal buftype=nofile bufhidden=hide noswapfile nomodeline
    autocmd BufUnload <buffer> Wipe(str2nr(expand('<abuf>')))
    setline(1, ['Aiw: ' .. project, ''] + lines)
    first = line('$')
    cursor(first, 1)
enddef

def Send(count: number, start: number, last: number)
    if busy
        echoerr 'Aiw is running'
        return
    endif
    if bufloaded(chat) && getcwd() != project
        echoerr 'Directory changed; run :Aiw here first'
        return
    endif
    var prompt: string
    if count > 0
        prompt = join(getline(start, last), "\n")
        if !bufloaded(chat)
            Show('')
        endif
        if trim(join(getbufline(chat, first, '$'), "\n")) != ''
            echoerr 'Unsent prompt in Aiw'
            return
        endif
        Write(prompt)
    elseif bufnr() == chat
        prompt = join(getline(first, '$'), "\n")
    else
        echoerr 'Open :Aiw or select lines'
        return
    endif
    if trim(prompt) == ''
        echoerr 'Empty prompt'
        return
    endif
    busy = true
    Write("\n[running]\n")
    try
        worker = job_start(['aiw', '-vim', '-session', session], {
            cwd: project, env: settings, mode: 'json', noblock: 1,
            callback: Stream, close_cb: Closed, err_mode: 'nl', err_cb: Diagnostic,
        })
        if job_status(worker) == 'fail'
            Finish('cannot start aiw')
            return
        endif
        ch_sendexpr(worker, prompt, {callback: Done})
    catch
        if job_status(worker) == 'run'
            job_stop(worker)
        endif
        Finish(v:exception)
    endtry
enddef

def Cancel()
    if busy
        ch_close_in(worker)
    endif
enddef

def Sessions()
    var items = Read('-sessions')
    if empty(items)
        echo 'No Aiw sessions in this project'
        return
    endif
    var choices = ['Aiw session']
    for item in items
        var label = len(choices) .. '. ' .. item.id .. '  ' .. item.prompt
        add(choices, strcharpart(label, 0, &columns))
    endfor
    var choice = inputlist(choices)
    if choice > 0 && choice <= len(items)
        Show(items[choice - 1].id)
    endif
enddef

def Select(key: string, value: string)
    settings[key] = value == '' ? input(key .. ': ', get(settings, key, getenv(key) ?? '')) : value
enddef

command AiwSessions Sessions()
command -nargs=? AiwModel Select('AIW_MODEL', <q-args>)
command -nargs=? AiwReasoning Select('AIW_REASONING_EFFORT', <q-args>)
command -nargs=? Aiw Show(<q-args>)
command -range AiwSend Send(<range>, <line1>, <line2>)
command AiwCancel Cancel()
